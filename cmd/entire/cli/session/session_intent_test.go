package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIntentStatePending(t *testing.T) {
	t.Parallel()
	setAt := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	later := setAt.Add(time.Minute)
	for _, tc := range []struct {
		name  string
		state IntentState
		want  bool
	}{
		{"no intent", IntentState{}, false},
		{"never sent", IntentState{Text: "ship it", SetAt: setAt}, true},
		{"sent", IntentState{Text: "ship it", SetAt: setAt, SentText: "ship it", SentSetAt: &setAt}, false},
		{"new text", IntentState{Text: "ship more", SetAt: later, SentText: "ship it", SentSetAt: &setAt}, true},
		// A resumed session restates the same text under a new time.
		{"same text restated", IntentState{Text: "ship it", SetAt: later, SentText: "ship it", SentSetAt: &setAt}, true},
		// State from a release that kept only the text is already settled.
		{"sent before intent_at was kept", IntentState{Text: "ship it", SetAt: setAt, SentText: "ship it"}, false},
		{"new text before intent_at was kept", IntentState{Text: "ship more", SetAt: setAt, SentText: "ship it"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, tc.state.Pending())
		})
	}
}

func TestIntentStateMayBeSent(t *testing.T) {
	t.Parallel()
	endedAt := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		state IntentState
		want  bool
	}{
		{"nothing sent", IntentState{Text: "ship it"}, false},
		{"accepted", IntentState{Text: "ship it", SentText: "ship it"}, true},
		{"intent in flight", IntentState{Text: "ship it", Attempt: &IntentAttempt{Key: "k", Intent: "ship it"}}, true},
		// The end's attempt replaces the one that carried the intent.
		{"end in flight", IntentState{Text: "ship it", Attempt: &IntentAttempt{Key: "k", EndedAt: &endedAt}}, true},
		{"attempt with neither", IntentState{Text: "ship it", Attempt: &IntentAttempt{Key: "k"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, tc.state.MayBeSent())
		})
	}
}

func TestIntentStateSendDueFor(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	stale := now.Add(-IntentStillHereInterval)
	later := now.Add(time.Hour)
	sent := IntentState{Text: "ship it", SetAt: stale, SentText: "ship it", SentSetAt: &stale, SeenAt: &now}
	ended := func(s IntentState) IntentState { s.EndedAt = &now; return s }
	for _, tc := range []struct {
		name    string
		state   IntentState
		enabled bool
		want    bool
	}{
		{"on, intent pending", IntentState{Text: "ship it", SetAt: now}, true, true},
		{"on, still here due", IntentState{Text: "ship it", SetAt: stale, SentText: "ship it", SentSetAt: &stale, SeenAt: &stale}, true, true},
		{"on, nothing due", sent, true, false},
		{"off, end of a sent intent", ended(sent), false, true},
		{"off, end of a newer intent than the one sent", ended(IntentState{Text: "ship more", SetAt: now, SentText: "ship it", SentSetAt: &stale}), false, true},
		{"off, end of an intent never sent", ended(IntentState{Text: "ship it", SetAt: now}), false, false},
		{"off, intent pending", IntentState{Text: "ship it", SetAt: now}, false, false},
		{"off, still here due", IntentState{Text: "ship it", SetAt: stale, SentText: "ship it", SentSetAt: &stale, SeenAt: &stale}, false, false},
		{"off, end blocked", func() IntentState { s := ended(sent); s.BlockedUntil = &later; return s }(), false, false},
		{"off, end already sent", func() IntentState { s := ended(sent); s.EndedSent = true; return s }(), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, tc.state.SendDueFor(now, tc.enabled))
		})
	}
}
