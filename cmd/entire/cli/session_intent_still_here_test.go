package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/stretchr/testify/require"
)

const stillHereSessionID = "still-here-session"

// setupStillHereRepo is a repo with session intent on, a session whose intent
// was sent, and a counting sessionIntentSpawn. NOT parallel: it changes CWD and
// replaces sessionIntentSpawn.
func setupStillHereRepo(t *testing.T, mutate func(*strategy.SessionState)) *atomic.Int32 {
	t.Helper()
	setupStopTestRepo(t)
	writeSessionIntentSetting(t, true)
	var spawns atomic.Int32
	spawn := sessionIntentSpawn
	sessionIntentSpawn = func(string, string) { spawns.Add(1) }
	t.Cleanup(func() { sessionIntentSpawn = spawn })

	now := time.Now()
	state := &strategy.SessionState{
		SessionID: stillHereSessionID, StartedAt: now, Phase: session.PhaseActive,
		SessionIntent: &session.IntentState{Text: "ship it", SetAt: now, SentText: "ship it", SeenAt: &now},
	}
	if mutate != nil {
		mutate(state)
	}
	require.NoError(t, strategy.SaveSessionState(t.Context(), state))
	return &spawns
}

func ageStillHere(st *strategy.SessionState) {
	old := time.Now().Add(-20 * time.Minute)
	st.SessionIntent.SeenAt = &old
	st.SessionIntent.SpawnedAt = &old
}

func runToolUse(t *testing.T, event *agent.Event) {
	t.Helper()
	ag := newMockAgent()
	ag.agentType = agent.AgentTypeClaudeCode
	require.NoError(t, handleLifecycleToolUse(t.Context(), ag, event))
}

func toolActivityEvent() *agent.Event {
	return &agent.Event{Type: agent.ToolUse, SessionID: stillHereSessionID, Timestamp: time.Now()}
}

func loadStillHereState(t *testing.T) *strategy.SessionState {
	t.Helper()
	state, err := strategy.LoadSessionState(t.Context(), stillHereSessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	return state
}

// A tool call in a long turn tells entire-api the session is still here once
// the last send is 15 minutes old.
func TestToolUse_StillHereDueStartsOneSender(t *testing.T) {
	spawns := setupStillHereRepo(t, ageStillHere)
	before := time.Now()

	runToolUse(t, toolActivityEvent())

	require.Equal(t, int32(1), spawns.Load())
	spawnedAt := loadStillHereState(t).SessionIntent.SpawnedAt
	require.NotNil(t, spawnedAt)
	require.False(t, spawnedAt.Before(before), "the spawn is recorded so the next tool call does not start another")
}

// Most tool calls have nothing to send. Those must not wait on the session
// lock or rewrite session state: Codex waits on its tool hook.
func TestToolUse_NotDueNeitherLocksNorWrites(t *testing.T) {
	spawns := setupStillHereRepo(t, nil)
	statePath := sessionStateFilePath(t)
	before, err := os.ReadFile(statePath)
	require.NoError(t, err)

	locked := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- strategy.MutateSessionState(t.Context(), stillHereSessionID, func(*strategy.SessionState) error {
			close(locked)
			<-release
			return strategy.ErrMutationSkip
		})
	}()
	<-locked

	done := make(chan error, 1)
	go func() {
		ag := newMockAgent()
		ag.agentType = agent.AgentTypeClaudeCode
		done <- handleLifecycleToolUse(t.Context(), ag, toolActivityEvent())
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("a tool call with nothing due waited on the session lock")
	}
	close(release)
	require.NoError(t, <-holderDone)

	require.Zero(t, spawns.Load())
	after, err := os.ReadFile(statePath)
	require.NoError(t, err)
	require.True(t, bytes.Equal(before, after), "session state must not be rewritten")
}

// A sender started within the last minute may still be running.
func TestToolUse_RespawnThrottled(t *testing.T) {
	spawns := setupStillHereRepo(t, func(st *strategy.SessionState) {
		ageStillHere(st)
		recent := time.Now().Add(-10 * time.Second)
		st.SessionIntent.SpawnedAt = &recent
	})

	runToolUse(t, toolActivityEvent())

	require.Zero(t, spawns.Load())
}

// An echo stating a new intent starts one sender, which also carries the
// still-here: the call does not start a second one.
func TestToolUse_NewIntentEchoStartsOneSender(t *testing.T) {
	spawns := setupStillHereRepo(t, ageStillHere)
	event := toolActivityEvent()
	event.SessionIntent = "ship it and the docs"

	runToolUse(t, event)

	require.Equal(t, int32(1), spawns.Load())
	require.Equal(t, "ship it and the docs", loadStillHereState(t).SessionIntent.Text)
}

// Restating the same intent records nothing new, but it is still activity.
func TestToolUse_SameIntentEchoStillSendsStillHere(t *testing.T) {
	spawns := setupStillHereRepo(t, ageStillHere)
	event := toolActivityEvent()
	event.SessionIntent = "ship it"

	runToolUse(t, event)

	require.Equal(t, int32(1), spawns.Load())
}

func TestToolUse_NoStillHere(t *testing.T) {
	future := time.Now().Add(time.Hour)
	ended := time.Now().Add(-time.Minute)
	tests := []struct {
		name    string
		mutate  func(*strategy.SessionState)
		off     bool
		session string
	}{
		{name: "setting off", mutate: ageStillHere, off: true},
		{name: "review session", mutate: func(st *strategy.SessionState) { ageStillHere(st); st.Kind = session.KindAgentReview }},
		{name: "no intent", mutate: func(st *strategy.SessionState) { st.SessionIntent = nil }},
		{name: "end already sent", mutate: func(st *strategy.SessionState) {
			ageStillHere(st)
			st.SessionIntent.EndedAt = &ended
			st.SessionIntent.EndedSent = true
		}},
		{name: "blocked", mutate: func(st *strategy.SessionState) { ageStillHere(st); st.SessionIntent.BlockedUntil = &future }},
		{name: "unknown session", mutate: ageStillHere, session: "no-such-session"},
		// `entire session stop` ends the session without ending its intent;
		// a late tool hook must not report the stopped session still here.
		{name: "session stopped", mutate: func(st *strategy.SessionState) {
			ageStillHere(st)
			st.Phase = session.PhaseEnded
			st.EndedAt = &ended
		}},
		{name: "phase ended only", mutate: func(st *strategy.SessionState) { ageStillHere(st); st.Phase = session.PhaseEnded }},
		{name: "end time only", mutate: func(st *strategy.SessionState) { ageStillHere(st); st.EndedAt = &ended }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spawns := setupStillHereRepo(t, tt.mutate)
			if tt.off {
				writeSessionIntentSetting(t, false)
			}
			event := toolActivityEvent()
			if tt.session != "" {
				event.SessionID = tt.session
			}

			runToolUse(t, event)

			require.Zero(t, spawns.Load())
		})
	}
}

// An ended session whose end is not yet sent still gets it sent: that is not
// a still-here.
func TestToolUse_EndedSessionStillSendsItsEnd(t *testing.T) {
	ended := time.Now().Add(-time.Minute)
	spawns := setupStillHereRepo(t, func(st *strategy.SessionState) {
		ageStillHere(st)
		st.Phase = session.PhaseEnded
		st.EndedAt = &ended
		st.SessionIntent.EndedAt = &ended
	})

	runToolUse(t, toolActivityEvent())

	require.Equal(t, int32(1), spawns.Load())
}

// The locked re-check refuses a still-here too: a session can be stopped
// between a tool hook's lock-free read and its lock.
func TestStillHereLockedCheck_SkipsStoppedSession(t *testing.T) {
	ended := time.Now().Add(-time.Minute)
	spawns := setupStillHereRepo(t, func(st *strategy.SessionState) {
		ageStillHere(st)
		st.Phase = session.PhaseEnded
		st.EndedAt = &ended
	})

	maybeSendSessionIntent(context.Background(), stillHereSessionID, false)

	require.Zero(t, spawns.Load())
}

// A still-here that failed (entire-api down, a 5xx) leaves SeenAt old, so one
// stays due. Tool calls retry it once per still-here interval, not every
// minute; an intent or an end still waiting to be sent is retried sooner.
func TestToolUse_FailedStillHereRetriesAtStillHereInterval(t *testing.T) {
	fiveMinutesAgo := time.Now().Add(-5 * time.Minute)
	ended := time.Now().Add(-6 * time.Minute)
	tests := []struct {
		name   string
		mutate func(*strategy.SessionState)
		want   int32
	}{
		{name: "still-here only", mutate: func(*strategy.SessionState) {}, want: 0},
		{name: "intent not yet sent", mutate: func(st *strategy.SessionState) { st.SessionIntent.SentText = "" }, want: 1},
		{name: "end not yet sent", mutate: func(st *strategy.SessionState) { st.SessionIntent.EndedAt = &ended }, want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spawns := setupStillHereRepo(t, func(st *strategy.SessionState) {
				ageStillHere(st)
				st.SessionIntent.SpawnedAt = &fiveMinutesAgo
				tt.mutate(st)
			})

			runToolUse(t, toolActivityEvent())

			require.Equal(t, tt.want, spawns.Load())
		})
	}
}

func sessionStateFilePath(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	path := filepath.Join(wd, ".git", "entire-sessions", stillHereSessionID+".json")
	_, err = os.Stat(path)
	require.NoError(t, err, "session state file")
	return path
}
