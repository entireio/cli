package opencode

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func v1Event(kind string, properties map[string]any) map[string]any {
	return map[string]any{"event": map[string]any{"type": kind, "properties": properties}}
}

func v1Message(session, id, role string) map[string]any {
	return v1Event("message.updated", map[string]any{"info": map[string]any{
		"id": id, "sessionID": session, "role": role,
	}})
}

func v1Assistant(session, id, parent string) map[string]any {
	return v1Event("message.updated", map[string]any{"info": map[string]any{
		"id": id, "sessionID": session, "role": "assistant", "parentID": parent,
	}})
}

func v1Chat(session, id string, parts ...map[string]any) map[string]any {
	return map[string]any{"chat": map[string]any{
		"input": map[string]any{"sessionID": session},
		"output": map[string]any{
			"message": map[string]any{"id": id, "role": "user", "sessionID": session},
			"parts":   parts,
		},
	}}
}

func v1Text(session, id, text string, synthetic bool) map[string]any {
	return v1Event("message.part.updated", map[string]any{"part": map[string]any{
		"messageID": id, "sessionID": session, "type": "text", "text": text, "synthetic": synthetic,
	}})
}

const injectV1Context = recordV1Hook + `if [ "$3" = turn-start ]; then
  case "$body" in
    *'"session_id":"ses_a"'*) echo '{"inject_context":"context A"}' ;;
    *'"session_id":"ses_b"'*) echo '{"inject_context":"context B"}' ;;
  esac
fi
`

func v1Transform(session string, want ...string) map[string]any {
	return map[string]any{"transform": map[string]any{"sessionID": session}, "wantSystem": append([]string{}, want...)}
}

func v1SessionEvent(kind, session string) map[string]any {
	return v1Event(kind, map[string]any{"info": map[string]any{"id": session}})
}

func v1Idle(session string) map[string]any {
	return v1Event("session.status", map[string]any{"sessionID": session, "status": map[string]any{"type": "idle"}})
}

func v1Busy(session string) map[string]any {
	return v1Event("session.status", map[string]any{"sessionID": session, "status": map[string]any{"type": "busy"}})
}

// The OpenCode 1 bus can start a prompt without awaiting session.created.
// Delay session-start so an overlapping first turn would finish before it.
func TestPlugin_FirstTurnWaitsForSessionStart(t *testing.T) {
	t.Parallel()
	created := v1SessionEvent("session.created", "ses_a")
	created["noWait"] = true
	const slowStart = `#!/bin/sh
body=$(cat)
if [ "$3" = session-start ]; then sleep 0.4; fi
printf '%s\t%s\n' "$3" "$body" >> "$HOOK_LOG"
`
	got := runPluginV1ScenarioWith(t, slowStart, []map[string]any{
		created, v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "first prompt", false),
		v1Busy("ses_a"), v1Transform("ses_a"), v1Assistant("ses_a", "reply", "m"),
		v1Idle("ses_a"), v1SessionEvent("session.deleted", "ses_a"),
	})
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a"}, hookStrings(got))
	require.Equal(t, "first prompt", got[1].Payload["prompt"])
}

func TestPlugin_TurnStartUsesCurrentAssistantModel(t *testing.T) {
	t.Parallel()
	var steps []map[string]any
	for _, model := range []string{"first", "switched"} {
		message := "msg-" + model
		steps = append(steps,
			v1Message("ses_a", message, "user"), v1Text("ses_a", message, "go", false), v1Busy("ses_a"),
			v1Event("message.updated", map[string]any{"info": map[string]any{
				"sessionID": "ses_a", "role": "assistant", "id": "reply-" + model, "parentID": message, "modelID": model,
			}}), v1Idle("ses_a"))
	}
	got := runPluginV1Scenario(t, steps)
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a",
		"turn-start:ses_a", "turn-end:ses_a"}, hookStrings(got))
	require.Equal(t, "first", got[1].Payload["model"])
	require.Equal(t, "switched", got[3].Payload["model"])
}

// Forks copy old messages, including their assistant replies. noReply saves
// a message through the normal chat hook, but never begins execution.
func TestPlugin_SavedMessagesWaitForExecution(t *testing.T) {
	t.Parallel()
	saved := []map[string]any{
		v1SessionEvent("session.created", "ses_a"),
		v1Message("ses_a", "copied", "user"), v1Text("ses_a", "copied", "history", false),
		v1Assistant("ses_a", "old", "copied"),
		v1Chat("ses_a", "draft", map[string]any{"type": "text", "text": "draft only"}),
		v1Message("ses_a", "draft", "user"), v1Text("ses_a", "draft", "draft only", false),
	}
	got := runPluginV1Scenario(t, append(saved, v1Event("server.instance.disposed", nil)))
	require.Equal(t, []string{"session-start:ses_a", "session-end:ses_a"}, hookStrings(got))
	got = runPluginV1Scenario(t, append(saved,
		v1Message("ses_a", "real", "user"), v1Text("ses_a", "real", "do this", false),
		v1Busy("ses_a"), v1Assistant("ses_a", "reply", "real"), v1Idle("ses_a"), v1Idle("ses_a")))
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a"}, hookStrings(got))
	require.Equal(t, "do this", got[1].Payload["prompt"])
}

// A resumed child has no session.created in this instance. OpenCode also
// dispatches events without awaiting the previous event handler.
func TestPlugin_ResumedChildHasNoTopLevelHooks(t *testing.T) {
	t.Parallel()
	for _, fromChat := range []bool{false, true} {
		steps := []map[string]any{{"parents": map[string]string{"child": "ses_a"}}}
		if fromChat {
			steps = append(steps, v1Chat("child", "c", map[string]any{"type": "text", "text": "resume"}))
		}
		msg := v1Message("child", "c", "user")
		msg["noWait"] = true
		got := runPluginV1Scenario(t, append(steps,
			msg, v1Text("child", "c", "resume", false), v1Busy("child"),
			before("child", "task"), v1Idle("child"),
			v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "parent", false),
			v1Busy("ses_a"), v1Assistant("ses_a", "reply", "m"), v1Idle("ses_a"), v1Event("server.instance.disposed", nil)))
		require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a"},
			hookStrings(got), "fromChat=%t", fromChat)
		require.Equal(t, "parent", got[1].Payload["prompt"])
	}
}

// Shell runs report busy before saving their own synthetic input. A draft
// must never start an unrelated shell turn, even without a prior idle.
func TestPlugin_ShellCannotStartFromDraft(t *testing.T) {
	t.Parallel()
	for _, idle := range []bool{true, false} {
		steps := []map[string]any{
			v1Chat("ses_a", "draft", map[string]any{"type": "text", "text": "saved only"}),
			v1Message("ses_a", "draft", "user"),
		}
		if idle {
			steps = append(steps, v1Idle("ses_a"))
		}
		got := runPluginV1Scenario(t, append(steps,
			v1Busy("ses_a"), v1Message("ses_a", "shell", "user"),
			v1Text("ses_a", "shell", "The following tool was executed by the user", true),
			v1Assistant("ses_a", "reply", "shell"), v1Idle("ses_a")))
		require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a"}, hookStrings(got))
		require.Empty(t, got[1].Payload["prompt"], "idle=%t", idle)
	}
}

func TestPlugin_PendingLookupPreservesEventOrder(t *testing.T) {
	t.Parallel()
	steps := []map[string]any{
		{"parents": map[string]string{}},
		v1Message("ses_a", "first", "user"), v1Text("ses_a", "first", "original", false),
		v1Busy("ses_a"), v1Message("ses_a", "queued", "user"), v1Text("ses_a", "queued", "addition", false),
		v1Assistant("ses_a", "reply1", "first"),
		v1Idle("ses_a"), v1Message("ses_a", "second", "user"), v1Text("ses_a", "second", "next", false),
		v1Busy("ses_a"), v1Assistant("ses_a", "reply2", "second"), v1Idle("ses_a"),
	}
	for _, step := range steps[:len(steps)-1] {
		step["noWait"] = true
	}
	got := runPluginV1Scenario(t, steps)
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a",
		"turn-start:ses_a", "turn-end:ses_a"}, hookStrings(got))
	require.Equal(t, "original", got[1].Payload["prompt"])
	require.Equal(t, "next", got[3].Payload["prompt"])
}

// User metadata normally arrives before the parts. Capture only real user
// text. A summary update or another copy of a part cannot start another turn.
func TestPlugin_UserPromptOnce(t *testing.T) {
	t.Parallel()
	for name, prefix := range map[string][]map[string]any{
		"plain": nil,
		"attachment before text": {
			v1Text("ses_a", "m", "read attached file", true),
			v1Text("ses_a", "m", "", false),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			steps := []map[string]any{v1Message("ses_a", "m", "user")}
			steps = append(steps, prefix...)
			steps = append(steps, v1Text("ses_a", "m", "the prompt", false),
				v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "duplicate", false),
				before("ses_a", "tool"))
			got := runPluginV1Scenario(t, steps)
			require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a"}, hookStrings(got))
			require.Equal(t, "the prompt", got[1].Payload["prompt"])
		})
	}
}

// chat.message exposes all parts before the message is saved, even when the
// event stream has not yet delivered the text by the first tool call.
func TestPlugin_PromptReadyBeforeFirstTool(t *testing.T) {
	t.Parallel()
	got := runPluginV1Scenario(t, []map[string]any{
		v1Chat("ses_a", "m",
			map[string]any{"type": "text", "synthetic": true, "text": "attachment"},
			map[string]any{"type": "text", "text": "commit this"},
			map[string]any{"type": "text", "text": "and push"}),
		v1Message("ses_a", "m", "user"),
		{"before": map[string]any{"tool": "bash", "sessionID": "ses_a", "callID": "c"}},
		v1Text("ses_a", "m", "commit this", false),
	})
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a"}, hookStrings(got))
	require.Equal(t, "commit this\nand push", got[1].Payload["prompt"])
}

func TestPlugin_MissingPromptStartsBeforeWork(t *testing.T) {
	t.Parallel()
	for name, boundary := range map[string]map[string]any{
		"tool":   {"before": map[string]any{"tool": "bash", "sessionID": "ses_a", "callID": "c"}},
		"system": v1Transform("ses_a", "context A"),
		"shell":  {"shell": map[string]any{"sessionID": "ses_a"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := runPluginV1ScenarioWith(t, injectV1Context, []map[string]any{
				v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "background result", true),
				v1Busy("ses_a"), boundary, v1Text("ses_a", "m", "late", false),
			})
			require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a"}, hookStrings(got))
			require.Empty(t, got[1].Payload["prompt"])
		})
	}
}

// OpenCode runs the last saved user message. A late part belonging to
// another message must not change which prompt starts the execution.
func TestPlugin_PendingMessagesUseExecutingPrompt(t *testing.T) {
	t.Parallel()
	got := runPluginV1Scenario(t, []map[string]any{
		v1Message("ses_a", "result", "user"), v1Text("ses_a", "result", "background", true),
		v1Message("ses_a", "first", "user"), v1Message("ses_a", "second", "user"),
		v1Text("ses_a", "second", "second prompt", false), v1Text("ses_a", "second", "duplicate", false),
		v1Text("ses_a", "first", "first prompt", false),
		before("ses_a", "tool"),
	})
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a"}, hookStrings(got))
	require.Equal(t, "second prompt", got[1].Payload["prompt"])
}

// Compaction and command follow-ups use the user role too. They and real
// prompts queued during execution must leave the original baseline intact.
func TestPlugin_OneTurnUntilIdle(t *testing.T) {
	t.Parallel()
	got := runPluginV1Scenario(t, []map[string]any{
		v1Message("ses_a", "first", "user"), v1Text("ses_a", "first", "start here", false),
		v1Busy("ses_a"), v1Assistant("ses_a", "reply1", "first"),
		v1Message("ses_a", "compact", "user"), v1Assistant("ses_a", "summary", "compact"),
		v1Message("ses_a", "continue", "user"), v1Text("ses_a", "continue", "continue", true),
		v1Assistant("ses_a", "reply", "continue"),
		v1Chat("ses_a", "queued", map[string]any{"type": "text", "text": "also this"}),
		v1Message("ses_a", "queued", "user"), v1Text("ses_a", "queued", "also this", false),
		before("ses_a", "tool"), v1Idle("ses_a"),
		v1Message("ses_a", "queued", "user"), v1Text("ses_a", "queued", "repeat", false),
		v1Message("ses_a", "next", "user"), v1Text("ses_a", "next", "next turn", false),
		v1Busy("ses_a"), v1Assistant("ses_a", "reply2", "next"), v1Idle("ses_a"),
	})
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a",
		"turn-start:ses_a", "turn-end:ses_a"}, hookStrings(got))
	require.Equal(t, "start here", got[1].Payload["prompt"])
	require.Equal(t, "next turn", got[3].Payload["prompt"])
}

// The title agent can use the same session and model as the coding agent,
// even with a custom title prompt. Only the latter has OpenCode's environment.
func TestPlugin_ContextReservedForCodingRequest(t *testing.T) {
	t.Parallel()
	title := v1Transform("ses_a")
	title["system"] = []string{"Generate a short title."}
	got := runPluginV1ScenarioWith(t, injectV1Context, []map[string]any{
		v1Message("ses_a", "m", "user"), title, v1Text("ses_a", "m", "actual prompt", false),
		title, v1Transform("ses_a", "context A"), v1Transform("ses_a"),
	})
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a"}, hookStrings(got))
	require.Equal(t, "actual prompt", got[1].Payload["prompt"])
}

func TestPlugin_SessionsStayIndependent(t *testing.T) {
	t.Parallel()
	got := runPluginV1ScenarioWith(t, injectV1Context, []map[string]any{
		v1SessionEvent("session.created", "ses_a"),
		v1SessionEvent("session.created", "ses_a"),
		v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "A", false),
		v1Busy("ses_a"), v1Assistant("ses_a", "reply", "m"),
		v1Message("ses_b", "m", "user"), v1Text("ses_b", "m", "B", false),
		v1Busy("ses_b"), v1Assistant("ses_b", "reply", "m"),
		v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "duplicate", false),
		v1ChildCreated("child", "ses_a"),
		v1Transform("child"), v1Transform("unknown"), {"transform": map[string]any{}, "wantSystem": []string{}}, v1Transform("ses_a", "context A"),
		v1Transform("ses_a"), v1Transform("ses_b", "context B"),
		v1Assistant("ses_b", "reply", "m"), v1Idle("ses_b"),
		v1Message("ses_a", "queued", "user"), v1Text("ses_a", "queued", "still A", false),
		v1Message("ses_b", "next", "user"), v1Text("ses_b", "next", "next B", false),
		v1Busy("ses_b"), v1Assistant("ses_b", "again", "next"),
		v1Event("server.instance.disposed", nil),
	})
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "session-start:ses_b",
		"turn-start:ses_b", "turn-end:ses_b", "turn-start:ses_b", "session-end:ses_a", "session-end:ses_b"}, hookStrings(got))
	require.Equal(t, "A", got[1].Payload["prompt"])
	require.Equal(t, "B", got[3].Payload["prompt"])
	require.Equal(t, "next B", got[5].Payload["prompt"])
}

func TestPlugin_DeletingAnotherSessionPreservesActiveSession(t *testing.T) {
	t.Parallel()
	got := runPluginV1ScenarioWith(t, injectV1Context, []map[string]any{
		v1SessionEvent("session.created", "old"),
		v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "A", false),
		v1Busy("ses_a"), v1Assistant("ses_a", "reply", "m"),
		v1SessionEvent("session.deleted", "old"),
		v1Transform("ses_a", "context A"), v1Message("ses_a", "m", "user"),
		v1Event("server.instance.disposed", nil),
	})
	require.Equal(t, []string{"session-start:old", "session-start:ses_a", "turn-start:ses_a",
		"session-end:old", "session-end:ses_a"}, hookStrings(got))
}

func TestPlugin_NestedChildArrivesBeforeParent(t *testing.T) {
	t.Parallel()
	got := runPluginTaskScenario(t, []map[string]any{
		v1ChildCreated("nested", "child"), v1ChildCreated("child", "ses_a"),
		before("nested", "call"), taskPart("nested", "part", "call", "leaf", "running"),
		afterIn("nested", "call", "leaf", false),
	})
	require.Len(t, got, 2)
	require.Equal(t, "ses_a", got[0].SessionID)
	require.Equal(t, "ses_a", got[1].SessionID)
}

// Closed sessions must not supply a context to the next use of the same ID.
func TestPlugin_ContextClearedOnClose(t *testing.T) {
	t.Parallel()
	for _, event := range []string{"session.deleted", "server.instance.disposed"} {
		t.Run(event, func(t *testing.T) {
			t.Parallel()
			got := runPluginV1ScenarioWith(t, injectV1Context, []map[string]any{
				v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "active", false),
				v1Busy("ses_a"), v1Assistant("ses_a", "reply", "m"),
				v1SessionEvent(event, "ses_a"),
				v1SessionEvent("session.created", "ses_a"), v1Transform("ses_a"),
			})
			require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "session-end:ses_a", "session-start:ses_a"}, hookStrings(got))
		})
	}
}

// OpenCode may publish an old assistant message again while a newer prompt
// is still arriving. An assistant can only confirm a pending parent.
func TestPlugin_AssistantOnlyStartsItsOwnPendingTurn(t *testing.T) {
	t.Parallel()
	got := runPluginV1Scenario(t, []map[string]any{
		v1Busy("ses_a"), // A shell execution can report busy before its input.
		v1Message("ses_a", "first", "user"), v1Text("ses_a", "first", "result", true),
		v1Assistant("ses_a", "reply", "first"),
		v1Idle("ses_a"),
		v1Message("ses_a", "second", "user"), v1Assistant("ses_a", "reply", "first"),
		v1Text("ses_a", "second", "real text", false), v1Busy("ses_a"), v1Assistant("ses_a", "reply2", "second"), v1Idle("ses_a"),
		v1Message("ses_a", "third", "user"),
		v1Assistant("ses_a", "reply", "first"), v1Message("ses_a", "old", "assistant"),
		v1Chat("ses_a", "third", map[string]any{"type": "text", "text": "late prompt"}),
		before("ses_a", "tool"),
	})
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a",
		"turn-start:ses_a", "turn-end:ses_a", "turn-start:ses_a"}, hookStrings(got))
	require.Empty(t, got[1].Payload["prompt"])
	require.Equal(t, "real text", got[3].Payload["prompt"])
	require.Equal(t, "late prompt", got[5].Payload["prompt"])
}

// A draft for a child can arrive before the event that identifies its
// parent. Later events without IDs must still reach the sole user session.
func TestPlugin_ChildPromptBeforeParentLink(t *testing.T) {
	t.Parallel()
	got := runPluginV1ScenarioWith(t, injectV1Context, []map[string]any{
		v1Message("ses_a", "m", "user"),
		v1Chat("child", "cm", map[string]any{"type": "text", "text": "child task"}),
		v1ChildCreated("child", "ses_a"),
		v1Message("child", "cm", "user"),
		v1Event("message.part.updated", map[string]any{"part": map[string]any{
			"messageID": "m", "type": "text", "text": "parent prompt",
		}}),
		{"transform": map[string]any{}, "wantSystem": []string{"context A"}},
		v1Event("session.status", map[string]any{"status": map[string]any{"type": "idle"}}),
		v1Event("server.instance.disposed", nil),
	})
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "turn-end:ses_a", "session-end:ses_a"}, hookStrings(got))
	require.Equal(t, "parent prompt", got[1].Payload["prompt"])
}
