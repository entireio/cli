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
