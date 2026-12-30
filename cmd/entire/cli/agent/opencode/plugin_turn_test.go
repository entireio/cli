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

// User metadata normally arrives before the parts. Only actual user text may
// start the turn. A summary update, or another copy of a part, cannot start it again.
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
		"tool":      {"before": map[string]any{"tool": "bash", "sessionID": "ses_a", "callID": "c"}},
		"system":    v1Transform("ses_a", "context A"),
		"assistant": v1Assistant("ses_a", "reply", "m"),
		"idle":      v1Event("session.status", map[string]any{"sessionID": "ses_a", "status": map[string]any{"type": "idle"}}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := runPluginV1ScenarioWith(t, injectV1Context, []map[string]any{
				v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "background result", true),
				boundary, v1Text("ses_a", "m", "late", false),
			})
			want := []string{"session-start:ses_a", "turn-start:ses_a"}
			if name == "idle" {
				want = append(want, "turn-end:ses_a")
			}
			require.Equal(t, want, hookStrings(got))
			require.Empty(t, got[1].Payload["prompt"])
		})
	}
}

// A background result may be followed by a real prompt before the next model
// call. Never send the synthetic turn after the real one, or consume its text.
func TestPlugin_PendingMessagesKeepTheirOrder(t *testing.T) {
	t.Parallel()
	got := runPluginV1Scenario(t, []map[string]any{
		v1Message("ses_a", "result", "user"), v1Text("ses_a", "result", "background", true),
		v1Message("ses_a", "first", "user"), v1Message("ses_a", "second", "user"),
		v1Text("ses_a", "second", "second prompt", false), v1Text("ses_a", "second", "duplicate", false),
		v1Text("ses_a", "first", "first prompt", false),
		before("ses_a", "tool"),
	})
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "turn-start:ses_a", "turn-start:ses_a"}, hookStrings(got))
	require.Empty(t, got[1].Payload["prompt"])
	require.Equal(t, "first prompt", got[2].Payload["prompt"])
	require.Equal(t, "second prompt", got[3].Payload["prompt"])
}

func TestPlugin_SessionsStayIndependent(t *testing.T) {
	t.Parallel()
	got := runPluginV1ScenarioWith(t, injectV1Context, []map[string]any{
		v1SessionEvent("session.created", "ses_a"),
		v1SessionEvent("session.created", "ses_a"),
		v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "A", false),
		v1Message("ses_b", "m", "user"), v1Text("ses_b", "m", "B", false),
		v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "duplicate", false),
		v1ChildCreated("child", "ses_a"),
		v1Transform("child"), v1Transform("unknown"), {"transform": map[string]any{}, "wantSystem": []string{}}, v1Transform("ses_a", "context A"),
		v1Transform("ses_a"), v1Transform("ses_b", "context B"),
		v1Event("server.instance.disposed", nil),
	})
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "session-start:ses_b",
		"turn-start:ses_b", "session-end:ses_a", "session-end:ses_b"}, hookStrings(got))
	require.Equal(t, "A", got[1].Payload["prompt"])
	require.Equal(t, "B", got[3].Payload["prompt"])
}

func TestPlugin_DeletingAnotherSessionPreservesActiveSession(t *testing.T) {
	t.Parallel()
	got := runPluginV1ScenarioWith(t, injectV1Context, []map[string]any{
		v1SessionEvent("session.created", "old"),
		v1Message("ses_a", "m", "user"), v1Text("ses_a", "m", "A", false),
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
				v1SessionEvent(event, "ses_a"),
				v1SessionEvent("session.created", "ses_a"), v1Transform("ses_a"),
			})
			require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "session-end:ses_a", "session-start:ses_a"}, hookStrings(got))
		})
	}
}

// OpenCode may publish an old assistant message again while a newer prompt
// is still arriving. An assistant can only confirm work through its parent.
func TestPlugin_AssistantOnlyStartsItsOwnPendingTurn(t *testing.T) {
	t.Parallel()
	got := runPluginV1Scenario(t, []map[string]any{
		v1Message("ses_a", "first", "user"), v1Text("ses_a", "first", "result", true),
		v1Message("ses_a", "second", "user"),
		v1Assistant("ses_a", "reply", "first"),
		v1Text("ses_a", "second", "real text", false),
		v1Message("ses_a", "third", "user"),
		v1Assistant("ses_a", "reply", "first"), v1Message("ses_a", "old", "assistant"),
		v1Chat("ses_a", "third", map[string]any{"type": "text", "text": "late prompt"}),
		before("ses_a", "tool"),
	})
	require.Equal(t, []string{"session-start:ses_a", "turn-start:ses_a", "turn-start:ses_a", "turn-start:ses_a"}, hookStrings(got))
	require.Empty(t, got[1].Payload["prompt"])
	require.Equal(t, "real text", got[2].Payload["prompt"])
	require.Equal(t, "late prompt", got[3].Payload["prompt"])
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
