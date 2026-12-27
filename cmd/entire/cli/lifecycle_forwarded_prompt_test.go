package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// forwardedPromptRepo starts turns from two agents whose hooks both fire for
// one session, as when a host runs its own hooks and Claude Code's.
type forwardedPromptRepo struct {
	t                *testing.T
	owner, forwarder *mockLifecycleAgent
}

const forwardedPromptSession = "forwarded-prompt"

func newForwardedPromptRepo(t *testing.T) *forwardedPromptRepo {
	t.Helper()
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "init.txt", "init")
	testutil.GitAdd(t, dir, "init.txt")
	testutil.GitCommit(t, dir, "init")
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	return &forwardedPromptRepo{
		t:         t,
		owner:     newMockAgent(),
		forwarder: &mockLifecycleAgent{name: "forwarded-agent", agentType: "Forwarded Agent"},
	}
}

func (r *forwardedPromptRepo) prompt(ag agent.Agent, prompt string) {
	r.t.Helper()
	require.NoError(r.t, DispatchLifecycleEvent(context.Background(), ag, &agent.Event{
		Type: agent.TurnStart, SessionID: forwardedPromptSession, Prompt: prompt, Timestamp: time.Now(),
	}))
}

func (r *forwardedPromptRepo) recorded() string {
	r.t.Helper()
	dir, err := paths.AbsPath(context.Background(), paths.SessionMetadataDirFromSessionID(forwardedPromptSession))
	require.NoError(r.t, err)
	data, err := os.ReadFile(filepath.Join(dir, paths.PromptFileName))
	require.NoError(r.t, err)
	return string(data)
}

// A prompt that two agents' hooks both report is recorded once, whichever
// fires first, and the same prompt typed again is recorded again.
func TestTurnStart_PromptReportedByTwoAgentsIsRecordedOnce(t *testing.T) {
	const sep = "\n\n---\n\n"
	for _, tc := range []struct {
		name  string
		order func(r *forwardedPromptRepo) []agent.Agent
	}{
		{"owner first", func(r *forwardedPromptRepo) []agent.Agent {
			return []agent.Agent{r.owner, r.forwarder, r.owner, r.forwarder}
		}},
		{"forwarder first", func(r *forwardedPromptRepo) []agent.Agent {
			return []agent.Agent{r.forwarder, r.owner, r.forwarder, r.owner}
		}},
		{"order changes between prompts", func(r *forwardedPromptRepo) []agent.Agent {
			return []agent.Agent{r.owner, r.forwarder, r.forwarder, r.owner}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newForwardedPromptRepo(t)
			for i, ag := range tc.order(r) {
				r.prompt(ag, "continue")
				want := "continue"
				if i >= 2 {
					want += sep + "continue"
				}
				if i%2 == 1 {
					require.Equal(t, want, r.recorded())
				}
			}
			r.prompt(r.owner, "next")
			require.Equal(t, "continue"+sep+"continue"+sep+"next", r.recorded())
		})
	}
}

// Once the session is known to be the owner's, its own hook is never taken for a
// forwarded one, so what keeps the prompt from being recorded again is that the
// other agent's hook has already done it.
func TestTurnStart_OwnersHookAfterTheForwardedOne(t *testing.T) {
	r := newForwardedPromptRepo(t)
	r.prompt(r.owner, "first")
	r.prompt(r.forwarder, "second")
	r.prompt(r.owner, "second")
	require.Equal(t, "first\n\n---\n\nsecond", r.recorded())
}

// The turn's start position belongs to the agent that owns the session. A
// forwarded hook knows no transcript, and must not reset it.
func TestTurnStart_ForwardedHookKeepsTheOwnersTurn(t *testing.T) {
	r := newForwardedPromptRepo(t)
	ctx := context.Background()
	r.prompt(r.owner, "go")

	preState, err := LoadPrePromptState(ctx, forwardedPromptSession)
	require.NoError(t, err)
	require.NotNil(t, preState)
	root, err := openTmpDir(ctx)
	require.NoError(t, err)
	name := tmpFile("pre-prompt-%s.json", forwardedPromptSession)
	before, err := root.ReadFile(name)
	require.NoError(t, err)
	state, err := strategy.LoadSessionState(ctx, forwardedPromptSession)
	require.NoError(t, err)

	testutil.WriteFile(t, ".", "made-by-the-turn.txt", "x")
	r.prompt(r.forwarder, "go")

	after, err := root.ReadFile(name)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after), "pre-prompt state was replaced")
	again, err := strategy.LoadSessionState(ctx, forwardedPromptSession)
	require.NoError(t, err)
	require.Equal(t, state.TurnID, again.TurnID, "a second turn was started")
}
