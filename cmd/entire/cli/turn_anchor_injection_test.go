package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/stretchr/testify/require"
)

// mockTurnAnchorAgent is a context injector that stores what it injects, so
// it gets the per-turn anchor.
type mockTurnAnchorAgent struct {
	mockContextInjectorAgent
}

var _ agent.TurnAnchorInjector = (*mockTurnAnchorAgent)(nil)

func newMockTurnAnchorAgent() *mockTurnAnchorAgent {
	return &mockTurnAnchorAgent{mockContextInjectorAgent: *newMockContextInjectorAgent()}
}

func (m *mockTurnAnchorAgent) StoresInjectedContext() bool { return true }

// mockNonStoringAnchorAgent implements TurnAnchorInjector but reports that it
// does not store injected context, so StoresTurnAnchors refuses it.
type mockNonStoringAnchorAgent struct {
	mockTurnAnchorAgent
}

func (m *mockNonStoringAnchorAgent) StoresInjectedContext() bool { return false }

func expectedTurnAnchor(t *testing.T, ag agent.Agent, sessionID, turnID string) string {
	t.Helper()
	require.NotEmpty(t, turnID, "session state must record a turn ID")
	anchor, err := agent.FormatTurnAnchor(ag.Name(), sessionID, turnID)
	require.NoError(t, err)
	return anchor
}

// Every turn carries an anchor with the TurnID session state saved for that
// turn, not the previous one. On the first turn the anchor and the pointer
// text share one payload, the anchor on its own first line.
func TestHandleLifecycleTurnStart_TurnAnchorOnEveryTurn(t *testing.T) {
	// Cannot use t.Parallel() because we use t.Chdir().
	sessionID := "test-turn-anchor-every-turn"
	setupContextInjectionRepo(t, sessionID, false)
	ag := newMockTurnAnchorAgent()

	first := runContextInjectionTurnWith(t, ag, sessionID)
	require.Len(t, *ag.injected, 1, "one payload per turn")
	anchor1 := expectedTurnAnchor(t, ag, sessionID, first.TurnID)
	firstText := (*ag.injected)[0]
	require.True(t, strings.HasPrefix(firstText, anchor1+"\n\n"), "anchor leads the first turn's payload: %q", firstText)
	require.Contains(t, firstText, "entire agent-help", "pointer text joins the anchor on the first turn")

	second := runContextInjectionTurnWith(t, ag, sessionID)
	require.NotEqual(t, first.TurnID, second.TurnID, "each turn gets a fresh turn ID")
	require.Len(t, *ag.injected, 2)
	require.Equal(t, expectedTurnAnchor(t, ag, sessionID, second.TurnID), (*ag.injected)[1],
		"later turns inject the anchor alone, with the new turn's ID")
}

// Review and investigate sessions skip the pointer text but still get the
// anchor: their checkpoints need placing in the log like any other.
func TestHandleLifecycleTurnStart_TurnAnchorInReviewSession(t *testing.T) {
	// Cannot use t.Parallel() because we use t.Chdir().
	sessionID := "test-turn-anchor-review"
	setupContextInjectionRepo(t, sessionID, false)
	ag := newMockTurnAnchorAgent()

	runContextInjectionTurnWith(t, ag, sessionID)
	require.NoError(t, strategy.MutateSessionState(context.Background(), sessionID, func(state *strategy.SessionState) error {
		state.Kind = session.KindAgentReview
		// Make the pointer due again, so only Kind keeps it out.
		state.ContextInjectionBaseDone = false
		state.ContextInjectionDecided = false
		return nil
	}))

	state := runContextInjectionTurnWith(t, ag, sessionID)
	require.Len(t, *ag.injected, 2)
	require.Equal(t, expectedTurnAnchor(t, ag, sessionID, state.TurnID), (*ag.injected)[1])
}

// A hook forwarded for a session another agent owns (Cursor running Claude
// Code's hooks) must not label that session with the forwarding agent's name.
func TestHandleLifecycleTurnStart_NoTurnAnchorForAnotherAgentsSession(t *testing.T) {
	// Cannot use t.Parallel() because we use t.Chdir().
	sessionID := "test-turn-anchor-foreign-owner"
	setupContextInjectionRepo(t, sessionID, false)
	ag := newMockTurnAnchorAgent()

	runContextInjectionTurnWith(t, ag, sessionID)
	require.NoError(t, strategy.MutateSessionState(context.Background(), sessionID, func(state *strategy.SessionState) error {
		state.AgentType = agent.AgentTypeCursor
		return nil
	}))

	state := runContextInjectionTurnWith(t, ag, sessionID)
	require.Equal(t, agent.AgentTypeCursor, state.AgentType)
	require.Len(t, *ag.injected, 1, "no anchor, and the pointer was already sent")
}

// A turn start whose state save fails records no turn, so no anchor goes out:
// the state still holds the previous turn's ID, which would mislabel this turn.
func TestHandleLifecycleTurnStart_NoTurnAnchorWhenTurnStartSaveFails(t *testing.T) {
	// Cannot use t.Parallel() because we use t.Chdir() and fail saves process-wide.
	sessionID := "test-turn-anchor-save-fails"
	setupContextInjectionRepo(t, sessionID, false)
	ag := newMockTurnAnchorAgent()

	first := runContextInjectionTurnWith(t, ag, sessionID)
	require.Len(t, *ag.injected, 1)

	restore := strategy.FailSessionStateSavesForTest(errors.New("disk full"))
	event := &agent.Event{Type: agent.TurnStart, SessionID: sessionID, Prompt: "hello"}
	err := handleLifecycleTurnStart(context.Background(), ag, event)
	restore()
	require.NoError(t, err, "a failed turn-start save does not fail the hook")

	state, err := strategy.LoadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.Equal(t, first.TurnID, state.TurnID, "the failed save left the previous turn's ID in state")
	require.Len(t, *ag.injected, 1, "no anchor for a turn start that saved nothing")
}

func runContextInjectionTurnWith(t *testing.T, ag *mockTurnAnchorAgent, sessionID string) *strategy.SessionState {
	t.Helper()
	event := &agent.Event{Type: agent.TurnStart, SessionID: sessionID, Prompt: "hello"}
	require.NoError(t, handleLifecycleTurnStart(context.Background(), ag, event))
	state, err := strategy.LoadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	return state
}

func TestTurnAnchorText(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	anchorAgent := newMockTurnAnchorAgent()
	owned := strategy.StartedTurn{TurnID: "a1b2c3d4e5f6", AgentType: anchorAgent.Type()}

	require.Equal(t, expectedTurnAnchor(t, anchorAgent, "sess-1", owned.TurnID),
		turnAnchorText(ctx, anchorAgent, "sess-1", owned))
	require.Equal(t, expectedTurnAnchor(t, anchorAgent, "sess-1", owned.TurnID),
		turnAnchorText(ctx, anchorAgent, "sess-1", strategy.StartedTurn{TurnID: owned.TurnID}),
		"an unknown owner does not block the anchor")

	require.Empty(t, turnAnchorText(ctx, anchorAgent, "sess-1", strategy.StartedTurn{AgentType: anchorAgent.Type()}),
		"no anchor when this turn start recorded no turn ID")
	require.Empty(t, turnAnchorText(ctx, anchorAgent, "sess-1", strategy.StartedTurn{TurnID: owned.TurnID, AgentType: agent.AgentTypeCursor}),
		"no anchor for another agent's session")
	require.Empty(t, turnAnchorText(ctx, anchorAgent, "sess 1", owned),
		"no anchor for a session ID the format cannot carry")
	require.Empty(t, turnAnchorText(ctx, newMockContextInjectorAgent(), "sess-1", owned),
		"no anchor for an agent that does not store injected context")
	require.Empty(t, turnAnchorText(ctx, &mockNonStoringAnchorAgent{mockTurnAnchorAgent: *newMockTurnAnchorAgent()}, "sess-1", owned),
		"no anchor for an anchor injector that reports it does not store injected context")
}

func TestJoinContextInjection(t *testing.T) {
	t.Parallel()
	require.Empty(t, joinContextInjection("", ""))
	require.Equal(t, "anchor", joinContextInjection("anchor", ""))
	require.Equal(t, "pointer", joinContextInjection("", "pointer"))
	require.Equal(t, "anchor\n\npointer", joinContextInjection("anchor", "pointer"))
}

// The anchor goes only to agents verified to store injected context in their
// transcript every turn. OpenCode injects into the system prompt, which it
// does not store.
func TestTurnAnchorInjectorAgents(t *testing.T) {
	t.Parallel()
	for name, want := range map[types.AgentName]bool{
		agent.AgentNameClaudeCode: true,
		agent.AgentNameCodex:      true,
		agent.AgentNamePi:         true,
		agent.AgentNameOpenCode:   false,
	} {
		ag, err := agent.Get(name)
		require.NoError(t, err, name)
		require.Equal(t, want, agent.StoresTurnAnchors(ag), name)
	}
}
