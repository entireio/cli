package cli

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/cloudsession"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

const testCloudRemoteSessionID = "cse_01ABCdef234567"

// clearCloudEnv blanks the caller-session and cloud variables so neither the
// developer's agent identity nor a real cloud env leaks into a test.
func clearCloudEnv(t *testing.T) {
	t.Helper()
	for _, name := range agent.CallerSessionEnvVars() {
		t.Setenv(name, "")
	}
	for _, name := range []string{
		cloudsession.EnvRemote, cloudsession.EnvRemoteSessionID,
		cloudsession.EnvSessionID, cloudsession.EnvSessionOwner,
	} {
		t.Setenv(name, "")
	}
}

func setCloudEnv(t *testing.T, sessionID, remoteID, owner string) {
	t.Helper()
	clearCloudEnv(t)
	t.Setenv(cloudsession.EnvRemote, "true")
	t.Setenv(cloudsession.EnvRemoteSessionID, remoteID)
	t.Setenv(cloudsession.EnvSessionID, sessionID)
	t.Setenv(cloudsession.EnvSessionOwner, owner)
}

func TestAdoptRemoteSessionEnv(t *testing.T) {
	// Not parallel: t.Setenv.
	const sid = "cloud-adopt-session"
	want := &checkpoint.RemoteSession{Provider: cloudsession.ProviderClaudeCodeCloud, SessionID: testCloudRemoteSessionID, OwnerKind: cloudsession.OwnerAccount}

	t.Run("records for a Claude Code session, review kind included", func(t *testing.T) {
		setCloudEnv(t, sid, testCloudRemoteSessionID, `{"account":true}`)
		state := &session.State{SessionID: sid, Kind: session.KindAgentReview}
		adoptRemoteSessionEnv(context.Background(), state, agent.AgentTypeClaudeCode, sid)
		assert.Equal(t, want, state.RemoteSession)
	})

	t.Run("other agents record nothing", func(t *testing.T) {
		setCloudEnv(t, sid, testCloudRemoteSessionID, `{"account":true}`)
		state := &session.State{SessionID: sid}
		adoptRemoteSessionEnv(context.Background(), state, agent.AgentTypeCodex, sid)
		assert.Nil(t, state.RemoteSession)
	})

	t.Run("a session owned by another agent records nothing", func(t *testing.T) {
		setCloudEnv(t, sid, testCloudRemoteSessionID, `{"account":true}`)
		state := &session.State{SessionID: sid, AgentType: agent.AgentTypeCodex}
		adoptRemoteSessionEnv(context.Background(), state, agent.AgentTypeClaudeCode, sid)
		assert.Nil(t, state.RemoteSession)
	})

	t.Run("a child session records nothing", func(t *testing.T) {
		setCloudEnv(t, "parent-session", testCloudRemoteSessionID, `{"account":true}`)
		state := &session.State{SessionID: sid}
		adoptRemoteSessionEnv(context.Background(), state, agent.AgentTypeClaudeCode, sid)
		assert.Nil(t, state.RemoteSession)
	})

	t.Run("no cloud env records nothing", func(t *testing.T) {
		clearCloudEnv(t)
		state := &session.State{SessionID: sid}
		adoptRemoteSessionEnv(context.Background(), state, agent.AgentTypeClaudeCode, sid)
		assert.Nil(t, state.RemoteSession)
	})
}

func newCloudTurnStartRepo(t *testing.T) {
	t.Helper()
	tmp := t.TempDir()
	testutil.InitRepo(t, tmp)
	testutil.WriteFile(t, tmp, "f.txt", "x")
	testutil.GitAdd(t, tmp, "f.txt")
	testutil.GitCommit(t, tmp, "init")
	t.Chdir(tmp)
	paths.ClearWorktreeRootCache()
}

func runCloudTurnStart(t *testing.T, sid string) *session.State {
	t.Helper()
	ag := newMockAgent()
	ag.agentType = agent.AgentTypeClaudeCode
	require.NoError(t, handleLifecycleTurnStart(context.Background(), ag, &agent.Event{
		Type: agent.TurnStart, SessionID: sid, Prompt: "hi", Timestamp: time.Now(),
	}))
	state, err := strategy.LoadSessionState(context.Background(), sid)
	require.NoError(t, err)
	require.NotNil(t, state)
	return state
}

// TestTurnStart_RecordsRemoteSessionOnce covers adoption through the real
// TurnStart mutation: recorded on the first turn and kept on a later turn
// whose env differs (a resumed or teleported session).
func TestTurnStart_RecordsRemoteSessionOnce(t *testing.T) {
	// Not parallel: t.Chdir and t.Setenv.
	newCloudTurnStartRepo(t)
	const sid = "cloud-turnstart-session"

	setCloudEnv(t, sid, testCloudRemoteSessionID, `{"owner":"account","account":true,"bot":false,"org_service":false}`)
	state := runCloudTurnStart(t, sid)
	want := &checkpoint.RemoteSession{Provider: cloudsession.ProviderClaudeCodeCloud, SessionID: testCloudRemoteSessionID, OwnerKind: cloudsession.OwnerAccount}
	assert.Equal(t, want, state.RemoteSession)

	setCloudEnv(t, sid, "cse_99ZZZzzz999999", `{"bot":true}`)
	state = runCloudTurnStart(t, sid)
	assert.Equal(t, want, state.RemoteSession, "a later turn must not overwrite the recorded remote session")
}
