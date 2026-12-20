package agent

import (
	"testing"
	"time"
)

// SessionIntentEnd is the one event that ends a session's intent without
// ending the session: a ToolUse that carries nothing else for the handler to
// act on.
func TestSessionIntentEnd(t *testing.T) {
	t.Parallel()
	before := time.Now()
	ev := SessionIntentEnd("abc")
	if ev.Type != ToolUse || ev.SessionID != "abc" || !ev.EndsSessionIntent {
		t.Fatalf("SessionIntentEnd = %+v, want a ToolUse for abc that ends its intent", ev)
	}
	if ev.SessionIntent != "" || ev.ToolUseID != "" || ev.ToolInput != nil {
		t.Fatalf("SessionIntentEnd = %+v, want no other ToolUse fields", ev)
	}
	if ev.Timestamp.Before(before) {
		t.Fatalf("Timestamp = %v, want at or after %v", ev.Timestamp, before)
	}
}
