package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPhaseFromString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  Phase
	}{
		{name: "active", input: "active", want: PhaseActive},
		{name: "active_committed", input: "active_committed", want: PhaseActive},
		{name: "idle", input: "idle", want: PhaseIdle},
		{name: "ended", input: "ended", want: PhaseEnded},
		{name: "empty_string_defaults_to_idle", input: "", want: PhaseIdle},
		{name: "unknown_string_defaults_to_idle", input: "bogus", want: PhaseIdle},
		{name: "uppercase_treated_as_unknown", input: "ACTIVE", want: PhaseIdle},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := PhaseFromString(tt.input)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPhase_IsActive(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		phase Phase
		want  bool
	}{
		{name: "active_is_active", phase: PhaseActive, want: true},
		{name: "idle_is_not_active", phase: PhaseIdle, want: false},
		{name: "ended_is_not_active", phase: PhaseEnded, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.phase.IsActive())
		})
	}
}

func TestEvent_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		event Event
		want  string
	}{
		{EventTurnStart, "TurnStart"},
		{EventTurnEnd, "TurnEnd"},
		{EventGitCommit, "GitCommit"},
		{EventSessionStart, "SessionStart"},
		{EventSessionStop, "SessionStop"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.event.String())
		})
	}
}

func TestAction_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		action Action
		want   string
	}{
		{ActionCondense, "Condense"},
		{ActionCondenseIfFilesTouched, "CondenseIfFilesTouched"},
		{ActionDiscardIfNoFiles, "DiscardIfNoFiles"},
		{ActionWarnStaleSession, "WarnStaleSession"},
		{ActionClearEndedAt, "ClearEndedAt"},
		{ActionUpdateLastInteraction, "UpdateLastInteraction"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.action.String())
		})
	}
}

// transitionCase is a single row in the transition table test.
type transitionCase struct {
	name        string
	current     Phase
	event       Event
	ctx         TransitionContext
	wantPhase   Phase
	wantActions []Action
}

// runTransitionTests runs a slice of transition cases as parallel subtests.
func runTransitionTests(t *testing.T, tests []transitionCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := Transition(tt.current, tt.event, tt.ctx)
			assert.Equal(t, tt.wantPhase, result.NewPhase, "unexpected NewPhase")
			assert.Equal(t, tt.wantActions, result.Actions, "unexpected Actions")
		})
	}
}

func TestTransitionFromIdle(t *testing.T) {
	t.Parallel()
	runTransitionTests(t, []transitionCase{
		{
			name:        "TurnStart_transitions_to_ACTIVE",
			current:     PhaseIdle,
			event:       EventTurnStart,
			wantPhase:   PhaseActive,
			wantActions: []Action{ActionUpdateLastInteraction},
		},
		{
			name:        "GitCommit_triggers_condense",
			current:     PhaseIdle,
			event:       EventGitCommit,
			wantPhase:   PhaseIdle,
			wantActions: []Action{ActionCondense},
		},
		{
			name:        "GitCommit_rebase_skips_everything",
			current:     PhaseIdle,
			event:       EventGitCommit,
			ctx:         TransitionContext{IsRebaseInProgress: true},
			wantPhase:   PhaseIdle,
			wantActions: nil,
		},
		{
			name:        "SessionStop_transitions_to_ENDED",
			current:     PhaseIdle,
			event:       EventSessionStop,
			wantPhase:   PhaseEnded,
			wantActions: []Action{ActionUpdateLastInteraction},
		},
		{
			name:        "SessionStart_is_noop",
			current:     PhaseIdle,
			event:       EventSessionStart,
			wantPhase:   PhaseIdle,
			wantActions: nil,
		},
		{
			name:        "TurnEnd_is_noop",
			current:     PhaseIdle,
			event:       EventTurnEnd,
			wantPhase:   PhaseIdle,
			wantActions: nil,
		},
	})
}

func TestTransitionFromActive(t *testing.T) {
	t.Parallel()
	runTransitionTests(t, []transitionCase{
		{
			name:        "TurnStart_stays_ACTIVE",
			current:     PhaseActive,
			event:       EventTurnStart,
			wantPhase:   PhaseActive,
			wantActions: []Action{ActionUpdateLastInteraction},
		},
		{
			name:        "TurnEnd_transitions_to_IDLE",
			current:     PhaseActive,
			event:       EventTurnEnd,
			wantPhase:   PhaseIdle,
			wantActions: []Action{ActionUpdateLastInteraction},
		},
		{
			name:        "GitCommit_condenses_immediately",
			current:     PhaseActive,
			event:       EventGitCommit,
			wantPhase:   PhaseActive,
			wantActions: []Action{ActionCondense},
		},
		{
			name:        "GitCommit_rebase_skips_everything",
			current:     PhaseActive,
			event:       EventGitCommit,
			ctx:         TransitionContext{IsRebaseInProgress: true},
			wantPhase:   PhaseActive,
			wantActions: nil,
		},
		{
			name:        "SessionStop_transitions_to_ENDED",
			current:     PhaseActive,
			event:       EventSessionStop,
			wantPhase:   PhaseEnded,
			wantActions: []Action{ActionUpdateLastInteraction},
		},
		{
			name:        "SessionStart_warns_stale_session",
			current:     PhaseActive,
			event:       EventSessionStart,
			wantPhase:   PhaseActive,
			wantActions: []Action{ActionWarnStaleSession},
		},
	})
}

func TestTransitionFromEnded(t *testing.T) {
	t.Parallel()
	runTransitionTests(t, []transitionCase{
		{
			name:        "TurnStart_transitions_to_ACTIVE",
			current:     PhaseEnded,
			event:       EventTurnStart,
			wantPhase:   PhaseActive,
			wantActions: []Action{ActionClearEndedAt, ActionUpdateLastInteraction},
		},
		{
			name:        "GitCommit_with_files_condenses",
			current:     PhaseEnded,
			event:       EventGitCommit,
			ctx:         TransitionContext{HasFilesTouched: true},
			wantPhase:   PhaseEnded,
			wantActions: []Action{ActionCondenseIfFilesTouched},
		},
		{
			name:        "GitCommit_without_files_discards",
			current:     PhaseEnded,
			event:       EventGitCommit,
			wantPhase:   PhaseEnded,
			wantActions: []Action{ActionDiscardIfNoFiles},
		},
		{
			name:        "GitCommit_rebase_skips_everything",
			current:     PhaseEnded,
			event:       EventGitCommit,
			ctx:         TransitionContext{IsRebaseInProgress: true},
			wantPhase:   PhaseEnded,
			wantActions: nil,
		},
		{
			name:        "SessionStart_transitions_to_IDLE",
			current:     PhaseEnded,
			event:       EventSessionStart,
			wantPhase:   PhaseIdle,
			wantActions: []Action{ActionClearEndedAt},
		},
		{
			name:        "TurnEnd_is_noop",
			current:     PhaseEnded,
			event:       EventTurnEnd,
			wantPhase:   PhaseEnded,
			wantActions: nil,
		},
		{
			name:        "SessionStop_is_noop",
			current:     PhaseEnded,
			event:       EventSessionStop,
			wantPhase:   PhaseEnded,
			wantActions: nil,
		},
	})
}

func TestTransitionBackwardCompat(t *testing.T) {
	t.Parallel()
	runTransitionTests(t, []transitionCase{
		{
			name:        "empty_phase_TurnStart_treated_as_IDLE",
			current:     Phase(""),
			event:       EventTurnStart,
			wantPhase:   PhaseActive,
			wantActions: []Action{ActionUpdateLastInteraction},
		},
		{
			name:        "empty_phase_GitCommit_treated_as_IDLE",
			current:     Phase(""),
			event:       EventGitCommit,
			wantPhase:   PhaseIdle,
			wantActions: []Action{ActionCondense},
		},
		{
			name:        "empty_phase_SessionStop_treated_as_IDLE",
			current:     Phase(""),
			event:       EventSessionStop,
			wantPhase:   PhaseEnded,
			wantActions: []Action{ActionUpdateLastInteraction},
		},
		{
			name:        "empty_phase_SessionStart_treated_as_IDLE",
			current:     Phase(""),
			event:       EventSessionStart,
			wantPhase:   PhaseIdle,
			wantActions: nil,
		},
		{
			name:        "empty_phase_TurnEnd_treated_as_IDLE",
			current:     Phase(""),
			event:       EventTurnEnd,
			wantPhase:   PhaseIdle,
			wantActions: nil,
		},
		{
			name:        "unknown_phase_TurnStart_treated_as_IDLE",
			current:     Phase("bogus"),
			event:       EventTurnStart,
			wantPhase:   PhaseActive,
			wantActions: []Action{ActionUpdateLastInteraction},
		},
	})
}

func TestTransition_rebase_GitCommit_is_noop_for_all_phases(t *testing.T) {
	t.Parallel()

	rebaseCtx := TransitionContext{IsRebaseInProgress: true}

	for _, phase := range allPhases {
		result := Transition(phase, EventGitCommit, rebaseCtx)
		assert.Empty(t, result.Actions,
			"rebase should produce empty actions for phase %s", phase)
		assert.Equal(t, phase, result.NewPhase,
			"rebase should not change phase for %s", phase)
	}
}

func TestTransition_all_phase_event_combinations_are_defined(t *testing.T) {
	t.Parallel()

	// Verify that calling Transition for every (phase, event) combination
	// does not panic and returns a valid phase.
	for _, phase := range allPhases {
		for _, event := range allEvents {
			result := Transition(phase, event, TransitionContext{})
			assert.NotEmpty(t, string(result.NewPhase),
				"Transition(%s, %s) returned empty phase", phase, event)

			// Verify the resulting phase is a known phase.
			normalized := PhaseFromString(string(result.NewPhase))
			assert.Equal(t, result.NewPhase, normalized,
				"Transition(%s, %s) returned non-canonical phase %q",
				phase, event, result.NewPhase)
		}
	}
}

func TestMermaidDiagram(t *testing.T) {
	t.Parallel()

	diagram := MermaidDiagram()

	// Verify the diagram contains expected state declarations.
	assert.Contains(t, diagram, "stateDiagram-v2")
	assert.Contains(t, diagram, "IDLE")
	assert.Contains(t, diagram, "ACTIVE")
	assert.Contains(t, diagram, "ENDED")
	assert.NotContains(t, diagram, "ACTIVE_COMMITTED")

	// Verify key transitions are present.
	assert.Contains(t, diagram, "idle --> active")
	assert.Contains(t, diagram, "active --> active") // ACTIVE+GitCommit stays ACTIVE
	assert.Contains(t, diagram, "ended --> idle")
	assert.Contains(t, diagram, "ended --> active")

	// Verify actions appear in labels.
	assert.Contains(t, diagram, "Condense")
	assert.Contains(t, diagram, "ClearEndedAt")
	assert.Contains(t, diagram, "WarnStaleSession")
	assert.NotContains(t, diagram, "MigrateShadowBranch")
}

// mockActionHandler records which handler methods were called.
type mockActionHandler struct {
	condenseCalled               bool
	condenseIfFilesTouchedCalled bool
	discardIfNoFilesCalled       bool
	warnStaleSessionCalled       bool
	returnErr                    error
}

func (m *mockActionHandler) HandleCondense(_ *State) error {
	m.condenseCalled = true
	return m.returnErr
}

func (m *mockActionHandler) HandleCondenseIfFilesTouched(_ *State) error {
	m.condenseIfFilesTouchedCalled = true
	return m.returnErr
}

func (m *mockActionHandler) HandleDiscardIfNoFiles(_ *State) error {
	m.discardIfNoFilesCalled = true
	return m.returnErr
}

func (m *mockActionHandler) HandleWarnStaleSession(_ *State) error {
	m.warnStaleSessionCalled = true
	return m.returnErr
}

func TestApplyTransition_SetsPhaseAndHandlesCommonActions(t *testing.T) {
	t.Parallel()

	state := &State{Phase: PhaseIdle}
	handler := &mockActionHandler{}
	result := TransitionResult{
		NewPhase: PhaseActive,
		Actions:  []Action{ActionUpdateLastInteraction},
	}

	err := ApplyTransition(context.Background(), state, result, handler)

	require.NoError(t, err)
	assert.Equal(t, PhaseActive, state.Phase)
	require.NotNil(t, state.LastInteractionTime)
	assert.False(t, handler.condenseCalled)
}

func TestApplyTransition_CallsHandlerForCondense(t *testing.T) {
	t.Parallel()

	state := &State{Phase: PhaseActive}
	handler := &mockActionHandler{}
	result := TransitionResult{
		NewPhase: PhaseIdle,
		Actions:  []Action{ActionCondense},
	}

	err := ApplyTransition(context.Background(), state, result, handler)

	require.NoError(t, err)
	assert.True(t, handler.condenseCalled)
	assert.Equal(t, PhaseIdle, state.Phase)
}

func TestApplyTransition_CallsHandlerForCondenseIfFilesTouched(t *testing.T) {
	t.Parallel()

	state := &State{Phase: PhaseEnded}
	handler := &mockActionHandler{}
	result := TransitionResult{
		NewPhase: PhaseEnded,
		Actions:  []Action{ActionCondenseIfFilesTouched},
	}

	err := ApplyTransition(context.Background(), state, result, handler)

	require.NoError(t, err)
	assert.True(t, handler.condenseIfFilesTouchedCalled)
}

func TestApplyTransition_CallsHandlerForDiscardIfNoFiles(t *testing.T) {
	t.Parallel()

	state := &State{Phase: PhaseEnded}
	handler := &mockActionHandler{}
	result := TransitionResult{
		NewPhase: PhaseEnded,
		Actions:  []Action{ActionDiscardIfNoFiles},
	}

	err := ApplyTransition(context.Background(), state, result, handler)

	require.NoError(t, err)
	assert.True(t, handler.discardIfNoFilesCalled)
}

func TestApplyTransition_CallsHandlerForWarnStaleSession(t *testing.T) {
	t.Parallel()

	state := &State{Phase: PhaseActive}
	handler := &mockActionHandler{}
	result := TransitionResult{
		NewPhase: PhaseActive,
		Actions:  []Action{ActionWarnStaleSession},
	}

	err := ApplyTransition(context.Background(), state, result, handler)

	require.NoError(t, err)
	assert.True(t, handler.warnStaleSessionCalled)
}

func TestApplyTransition_ClearsEndedAt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		fullyCondensed bool
		newPhase       Phase
		actions        []Action
	}{
		{
			name:     "SessionStart_to_IDLE",
			newPhase: PhaseIdle,
			actions:  []Action{ActionClearEndedAt},
		},
		{
			name:     "TurnStart_to_ACTIVE",
			newPhase: PhaseActive,
			actions:  []Action{ActionClearEndedAt, ActionUpdateLastInteraction},
		},
		{
			name:           "TurnStart_clears_FullyCondensed",
			fullyCondensed: true,
			newPhase:       PhaseActive,
			actions:        []Action{ActionClearEndedAt, ActionUpdateLastInteraction},
		},
		{
			name:           "SessionStart_clears_FullyCondensed",
			fullyCondensed: true,
			newPhase:       PhaseIdle,
			actions:        []Action{ActionClearEndedAt},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			endedAt := time.Now().Add(-time.Hour)
			state := &State{Phase: PhaseEnded, EndedAt: &endedAt, FullyCondensed: tt.fullyCondensed}
			handler := &mockActionHandler{}
			result := TransitionResult{NewPhase: tt.newPhase, Actions: tt.actions}

			err := ApplyTransition(context.Background(), state, result, handler)

			require.NoError(t, err)
			assert.Nil(t, state.EndedAt)
			assert.False(t, state.FullyCondensed,
				"FullyCondensed must be cleared when ActionClearEndedAt runs")
		})
	}
}

func TestApplyTransition_ReturnsHandlerError_ButSetsPhase(t *testing.T) {
	t.Parallel()

	state := &State{Phase: PhaseActive}
	handler := &mockActionHandler{returnErr: errors.New("condense failed")}
	result := TransitionResult{
		NewPhase: PhaseIdle,
		Actions:  []Action{ActionCondense},
	}

	err := ApplyTransition(context.Background(), state, result, handler)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "condense failed")
	// Phase must still be set even though handler failed.
	assert.Equal(t, PhaseIdle, state.Phase)
}

func TestApplyTransition_StopsOnFirstHandlerError(t *testing.T) {
	t.Parallel()

	state := &State{Phase: PhaseActive}
	handler := &mockActionHandler{returnErr: errors.New("condense failed")}
	result := TransitionResult{
		NewPhase: PhaseIdle,
		Actions:  []Action{ActionCondense, ActionWarnStaleSession},
	}

	err := ApplyTransition(context.Background(), state, result, handler)

	require.Error(t, err)
	assert.True(t, handler.condenseCalled)
	assert.False(t, handler.warnStaleSessionCalled, "should stop on first error")
}

func TestApplyTransition_UpdateLastInteractionRunsDespiteHandlerError(t *testing.T) {
	t.Parallel()

	state := &State{Phase: PhaseEnded}
	handler := &mockActionHandler{returnErr: errors.New("condense failed")}
	result := TransitionResult{
		NewPhase: PhaseEnded,
		Actions:  []Action{ActionCondenseIfFilesTouched, ActionUpdateLastInteraction},
	}

	err := ApplyTransition(context.Background(), state, result, handler)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "condense failed")
	assert.True(t, handler.condenseIfFilesTouchedCalled)
	require.NotNil(t, state.LastInteractionTime, "UpdateLastInteraction must run despite earlier handler error")
}

func TestApplyTransition_ClearEndedAtRunsDespiteHandlerError(t *testing.T) {
	t.Parallel()

	endedAt := time.Now().Add(-time.Hour)
	state := &State{Phase: PhaseEnded, EndedAt: &endedAt}
	handler := &mockActionHandler{returnErr: errors.New("condense failed")}
	// Synthetic action list to test the mechanism: no real transition produces
	// this exact ordering, but it verifies that ClearEndedAt (common) always
	// runs even when a preceding handler action fails.
	result := TransitionResult{
		NewPhase: PhaseEnded,
		Actions:  []Action{ActionCondenseIfFilesTouched, ActionClearEndedAt},
	}

	err := ApplyTransition(context.Background(), state, result, handler)

	require.Error(t, err)
	assert.Nil(t, state.EndedAt, "ClearEndedAt must run despite earlier handler error")
}

// transitions the doc deliberately leaves out: they change nothing, so drawing
// them would only add noise to the scenario document.
var undocumentedNoOps = []string{
	"idle --> idle : TurnEnd",
	"idle --> idle : SessionStart",
	"ended --> ended : TurnEnd",
	"ended --> ended : SessionStop",
	"ended --> ended : Compaction",
}

// undocumentedActions are run on nearly every edge and would only add noise to
// the diagram, so the doc leaves them out. Every other action must be shown:
// whether an edge condenses, discards or does nothing is what the scenarios
// document is about.
var undocumentedActions = map[string]bool{
	ActionUpdateLastInteraction.String(): true,
}

// TestCheckpointScenariosDiagramMatchesCode keeps the hand-written diagram in
// checkpoint-scenarios.md in step with the state machine: the doc must show
// every transition except the listed no-ops, no transition the machine lacks,
// and each transition's actions except the listed bookkeeping ones.
func TestCheckpointScenariosDiagramMatchesCode(t *testing.T) {
	t.Parallel()

	docPath := filepath.Join("..", "..", "..", "..", "docs", "architecture", "checkpoint-scenarios.md")
	content, err := os.ReadFile(docPath)
	require.NoError(t, err)

	// A CRLF checkout (core.autocrlf) must not hide the diagram from the parser.
	block, ok := firstMermaidStateDiagram(strings.ReplaceAll(string(content), "\r\n", "\n"))
	require.True(t, ok, "checkpoint-scenarios.md has no state diagram")

	docEdges, docDuplicates := mermaidEdges(block)
	codeEdges, codeDuplicates := mermaidEdges(MermaidDiagram())
	require.NotEmpty(t, codeEdges, "no transitions parsed from MermaidDiagram(); the parser no longer matches its format")
	require.Empty(t, codeDuplicates, "MermaidDiagram() draws these transitions more than once")
	// A second line for the same transition would overwrite the first in the
	// map, so a stale duplicate with the wrong actions could hide behind it.
	assert.Empty(t, docDuplicates, "transitions the doc draws more than once")

	// An allowlisted no-op stays exempt only while it is one: once the machine
	// gives it an action, or drops it, the allowlist entry is wrong.
	omitted := make(map[string]bool, len(undocumentedNoOps))
	for _, edge := range undocumentedNoOps {
		omitted[edge] = true
		actions, exists := codeEdges[edge]
		if assert.True(t, exists, "undocumentedNoOps lists %q, which the state machine no longer has", edge) {
			assert.Empty(t, actions, "undocumentedNoOps lists %q, which now runs %s: draw it in the doc and drop it from the list", edge, actions)
		}
	}

	var missing, extra, wrongActions []string
	for edge, actions := range codeEdges {
		docActions, shown := docEdges[edge]
		switch {
		case !shown && !omitted[edge]:
			missing = append(missing, edge)
		case shown && docActions != actions:
			wrongActions = append(wrongActions, fmt.Sprintf("%s: doc shows %q, code runs %q", edge, docActions, actions))
		}
	}
	for edge := range docEdges {
		if _, ok := codeEdges[edge]; !ok {
			extra = append(extra, edge)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	sort.Strings(wrongActions)

	assert.Empty(t, missing, "transitions of the state machine that the doc neither shows nor lists as an omitted no-op")
	assert.Empty(t, extra, "transitions in the doc that the state machine does not have")
	assert.Empty(t, wrongActions, "transitions whose actions in the doc differ from the code (UpdateLastInteraction is left out on purpose)")
}

// firstMermaidStateDiagram returns the body of the first mermaid block that
// holds a state diagram.
func firstMermaidStateDiagram(doc string) (string, bool) {
	const fence = "```mermaid\n"
	rest := doc
	for {
		start := strings.Index(rest, fence)
		if start < 0 {
			return "", false
		}
		rest = rest[start+len(fence):]
		end := strings.Index(rest, "```")
		if end < 0 {
			return "", false
		}
		if block := rest[:end]; strings.Contains(block, "stateDiagram") {
			return block, true
		}
		rest = rest[end:]
	}
}

// mermaidEdges maps each "from --> to : event [condition]" edge of a state
// diagram to its actions, sorted and comma-joined, without the ones in
// undocumentedActions, and lists the edges drawn more than once. State
// declarations, the start marker and parenthetical annotations are dropped, so
// the doc can keep its hook names next to the events.
func mermaidEdges(diagram string) (map[string]string, []string) {
	edges := make(map[string]string)
	var duplicates []string
	for _, line := range strings.Split(diagram, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "stateDiagram") || strings.HasPrefix(line, "state ") {
			continue
		}
		from, rest, found := strings.Cut(line, "-->")
		if !found {
			continue
		}
		from = strings.TrimSpace(from)
		if from == "[*]" {
			continue
		}
		to, label, _ := strings.Cut(rest, ":")
		label, actionList, _ := strings.Cut(label, "/")
		label = strings.TrimSpace(label)
		if i := strings.Index(label, "("); i >= 0 {
			label = strings.TrimSpace(label[:i])
		}
		var actions []string
		for action := range strings.SplitSeq(actionList, ",") {
			if action = strings.TrimSpace(action); action != "" && !undocumentedActions[action] {
				actions = append(actions, action)
			}
		}
		sort.Strings(actions)
		key := fmt.Sprintf("%s --> %s : %s", strings.ToLower(from), strings.ToLower(strings.TrimSpace(to)), label)
		if _, seen := edges[key]; seen {
			duplicates = append(duplicates, key)
		}
		edges[key] = strings.Join(actions, ", ")
	}
	return edges, duplicates
}
