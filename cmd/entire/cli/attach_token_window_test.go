package cli

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/redact"
	"github.com/stretchr/testify/require"
)

// A hook that checkpoints while attach waits at its prompt moves the token
// offset and records newer totals; attach must not move the offset back or
// overwrite those totals with the older ones it computed before the wait.
func TestSaveAttachSessionState_KeepsTokenOffsetMovedMeanwhile(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "init")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	t.Chdir(dir)
	ctx := context.Background()

	store, err := session.NewStateStore(ctx)
	require.NoError(t, err)
	cpID := id.MustCheckpointID("a1b2c3d4e5f6")

	for _, tc := range []struct {
		name string
		// hookMovedTo is the token offset on disk when attach saves; -1 means
		// the session had no state at all.
		hookMovedTo int
		// pendingOnDisk is the pending total on disk; attach read 3.
		pendingOnDisk int
		// checkpointOnDisk is LastCheckpointID on disk; attach read none.
		checkpointOnDisk id.CheckpointID
		// phaseOnDisk is the session's phase on disk; empty means running.
		phaseOnDisk session.Phase
		// quietFor is how long the session has had no interaction.
		quietFor time.Duration
		// owner is the session's recorded agent process; "" records none,
		// "alive" this test process and "dead" this process
		// with a different start time, which reads as an exited one.
		owner         string
		wantStart     int
		wantPendingOK bool
		wantTotal     int
	}{
		// The session is running: its Stop adds the turn, so attach keeps the hooks' total.
		{name: "unchanged", hookMovedTo: 2, pendingOnDisk: 3, wantStart: 4, wantTotal: 12},
		{name: "moved by a hook", hookMovedTo: 6, pendingOnDisk: 3, wantStart: 6, wantPendingOK: true, wantTotal: 12},
		{name: "turn added by a stop", hookMovedTo: 2, pendingOnDisk: 5, wantStart: 2, wantPendingOK: true, wantTotal: 12},
		{name: "condensed in place", hookMovedTo: 2, pendingOnDisk: 3, checkpointOnDisk: id.MustCheckpointID("b1b2c3d4e5f6"), wantStart: 2, wantPendingOK: true, wantTotal: 12},
		// No Stop will come for these, so attach takes the whole-transcript total.
		{name: "stuck running session", hookMovedTo: 2, pendingOnDisk: 3, quietFor: 2 * session.StuckActiveThreshold, wantStart: 4, wantTotal: 9},
		{name: "exited agent", hookMovedTo: 2, pendingOnDisk: 3, owner: "dead", wantStart: 4, wantTotal: 9},
		// A live agent's long turn still ends in a Stop, however quiet.
		{name: "quiet live agent", hookMovedTo: 2, pendingOnDisk: 3, quietFor: 2 * session.StuckActiveThreshold, owner: "alive", wantStart: 4, wantTotal: 12},
		{name: "idle session", hookMovedTo: 2, pendingOnDisk: 3, phaseOnDisk: session.PhaseIdle, wantStart: 4, wantTotal: 9},
		{name: "no earlier state", hookMovedTo: -1, wantStart: 4, wantTotal: 9},
	} {
		sessionID := "attach-window-" + strings.ReplaceAll(tc.name, " ", "-")
		var loaded *session.State
		if tc.hookMovedTo >= 0 {
			loaded = &session.State{
				SessionID:            sessionID,
				AgentType:            agent.AgentTypeClaudeCode,
				CheckpointTokenUsage: &agent.TokenUsage{OutputTokens: 3},
			}
			loaded.SetTokenStart(2)

			phase := tc.phaseOnDisk
			if phase == "" {
				phase = session.PhaseActive
			}
			lastInteraction := time.Now().Add(-tc.quietFor)
			onDisk := &session.State{
				SessionID:            sessionID,
				AgentType:            agent.AgentTypeClaudeCode,
				Phase:                phase,
				StartedAt:            lastInteraction,
				LastInteractionTime:  &lastInteraction,
				TokenUsage:           &agent.TokenUsage{OutputTokens: 12, SubagentTokens: &agent.TokenUsage{OutputTokens: 1}},
				CheckpointTokenUsage: &agent.TokenUsage{OutputTokens: tc.pendingOnDisk},
				LastCheckpointID:     tc.checkpointOnDisk,
			}
			if tc.owner != "" {
				owner, ok := proclive.IdentityOf(os.Getpid())
				if !ok {
					if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
						t.Fatalf("%s: cannot fingerprint the test process", tc.name)
					}
					continue // process liveness is unknown on this platform
				}
				if tc.owner == "dead" {
					owner.Start = "not-" + owner.Start
				}
				onDisk.Owner = &owner
			}
			onDisk.SetTokenStart(tc.hookMovedTo)
			require.NoError(t, store.Save(ctx, onDisk))
		}

		// transcriptEnd 7 moves an ended session's display offset, which a
		// state without its own token offset would otherwise be read through.
		require.NoError(t, saveAttachSessionState(ctx, nil, loaded, sessionID, agent.AgentTypeClaudeCode,
			"/t.jsonl", "", cpID, transcriptMetadata{}, &agent.TokenUsage{OutputTokens: 9}, 4, 7, attachOptions{}, nil, false), tc.name)

		got, err := store.Load(ctx, sessionID)
		require.NoError(t, err)
		require.Equal(t, tc.wantStart, got.TokenStart(), tc.name)
		require.Equal(t, tc.wantPendingOK, got.CheckpointTokenUsage != nil, tc.name)
		require.NotNil(t, got.TokenUsage, tc.name)
		require.Equal(t, tc.wantTotal, got.TokenUsage.OutputTokens, tc.name)
		if tc.hookMovedTo >= 0 {
			// The transcript reports no subagents, so the hooks' total is kept.
			require.NotNil(t, got.TokenUsage.SubagentTokens, tc.name)
		}
	}
}

// On a ledger session, attach's checkpoint stored what its own reading of the
// ledger had grown by. Saving marks exactly that as checkpointed: a Stop that
// read further while attach waited keeps its tokens pending, and a session
// whose hooks have not activated the ledger yet takes attach's reading.
func TestSaveAttachSessionState_LedgerMarksOnlyWhatAttachRead(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "init")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	t.Chdir(dir)
	ctx := context.Background()

	store, err := session.NewStateStore(ctx)
	require.NoError(t, err)
	cpID := id.MustCheckpointID("a1b2c3d4e5f6")

	ledgerAt := func(output int) *session.TokenLedger {
		l := &session.TokenLedger{}
		l.Activate(nil, nil)
		l.Observe(agent.CumulativeObservation{Total: &agent.TokenUsage{OutputTokens: output, APICallCount: 1}})
		return l
	}

	for _, tc := range []struct {
		name        string
		onDisk      *session.TokenLedger // nil: no state on disk
		wantTotal   int
		wantPending int
	}{
		{name: "a Stop read further while attach waited", onDisk: ledgerAt(150), wantTotal: 150, wantPending: 50},
		{name: "unchanged since attach read", onDisk: ledgerAt(100), wantTotal: 100},
		{name: "hooks have not activated the ledger", onDisk: &session.TokenLedger{}, wantTotal: 100},
		{name: "no state on disk", wantTotal: 100},
	} {
		sessionID := "attach-ledger-" + strings.ReplaceAll(tc.name, " ", "-")
		loaded := &session.State{SessionID: sessionID, AgentType: agent.AgentTypeClaudeCode, TokenLedger: ledgerAt(100)}
		if tc.onDisk != nil {
			now := time.Now()
			require.NoError(t, store.Save(ctx, &session.State{
				SessionID:            sessionID,
				AgentType:            agent.AgentTypeClaudeCode,
				Phase:                session.PhaseActive,
				StartedAt:            now,
				LastInteractionTime:  &now,
				TokenLedger:          tc.onDisk,
				CheckpointTokenUsage: &agent.TokenUsage{OutputTokens: 3},
			}))
		}

		require.NoError(t, saveAttachSessionState(ctx, nil, loaded, sessionID, agent.AgentTypeClaudeCode,
			"/t.jsonl", "", cpID, transcriptMetadata{}, loaded.TokenLedger.Total(), 4, 7, attachOptions{}, nil, false), tc.name)

		got, err := store.Load(ctx, sessionID)
		require.NoError(t, err)
		require.True(t, got.TokenLedger.IsActive(), tc.name)
		require.Equal(t, tc.wantTotal, got.TokenUsage.OutputTokens, tc.name)
		if tc.wantPending == 0 {
			require.False(t, got.TokenLedger.HasPending(), tc.name)
		} else {
			require.NotNil(t, got.TokenLedger.Pending(), tc.name)
			require.Equal(t, tc.wantPending, got.TokenLedger.Pending().OutputTokens, tc.name)
		}
		if tc.onDisk != nil && !tc.onDisk.IsActive() {
			require.Nil(t, got.CheckpointTokenUsage, "%s: the per-turn window hands over to the ledger", tc.name)
		}
	}
}

// An attach checkpoint records the session's running total for a ledger
// session, like a condensed one, and none for a per-turn or new session.
func TestAttachWriteOptions_SessionTokenUsage(t *testing.T) {
	t.Parallel()
	ledger := &session.TokenLedger{}
	ledger.Activate(nil, nil)
	ledger.Observe(agent.CumulativeObservation{Total: &agent.TokenUsage{OutputTokens: 40, APICallCount: 1}})
	opts := func(state *session.State) *agent.TokenUsage {
		return attachWriteOptions(context.Background(), attachLinkPlan{}, id.MustCheckpointID("a1b2c3d4e5f6"), false, "s",
			&claudecode.ClaudeCodeAgent{}, redact.RedactedBytes{}, transcriptMetadata{}, attachTranscriptWindow{}, &GitAuthor{}, nil, state, attachOptions{}, nil).SessionTokenUsage
	}
	got := opts(&session.State{TokenLedger: ledger, TokenUsage: ledger.Total()})
	require.NotNil(t, got)
	require.Equal(t, 40, got.OutputTokens)
	require.Nil(t, opts(&session.State{TokenUsage: &agent.TokenUsage{OutputTokens: 40}}), "per-turn session")
	require.Nil(t, opts(nil), "new session")
}

// An attach checkpoint carries the session's recorded cloud identity, and
// none for a session without one or with no state.
func TestAttachWriteOptions_RemoteSession(t *testing.T) {
	t.Parallel()
	rs := &checkpoint.RemoteSession{Provider: "claude-code-cloud", SessionID: "cse_01ABCdef234567", OwnerKind: "account"}
	opts := func(state *session.State) *checkpoint.RemoteSession {
		return attachWriteOptions(context.Background(), attachLinkPlan{}, id.MustCheckpointID("a1b2c3d4e5f6"), false, "s",
			&claudecode.ClaudeCodeAgent{}, redact.RedactedBytes{}, transcriptMetadata{}, attachTranscriptWindow{}, &GitAuthor{}, nil, state, attachOptions{}, nil).RemoteSession
	}
	require.Equal(t, rs, opts(&session.State{RemoteSession: rs}))
	require.Nil(t, opts(&session.State{}), "local session")
	require.Nil(t, opts(nil), "new session")
}
