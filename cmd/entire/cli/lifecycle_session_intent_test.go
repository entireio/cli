package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/provenance"
	transcriptlib "github.com/entireio/cli/transcript"
	"github.com/stretchr/testify/require"
)

// A missing session_intent key means on: a normal session is asked for its
// intent without anyone having turned it on.
func TestHandleLifecycleTurnStart_SessionIntentOnByDefault(t *testing.T) {
	// Cannot use t.Parallel() because we use t.Chdir().
	sessionID := "test-session-intent-default-on"
	setupContextInjectionRepo(t, sessionID, true)
	require.NoError(t, saveTrailsEnabledForRepo(context.Background(), false))
	require.NoError(t, os.MkdirAll(filepath.Dir(EntireSettingsFile), 0o755))
	require.NoError(t, os.WriteFile(EntireSettingsFile, []byte(`{"enabled": true}`), 0o644))
	ag := newMockContextInjectorAgent()

	runContextInjectionTurn(t, ag, sessionID)
	require.Len(t, *ag.injected, 1)
	require.Contains(t, (*ag.injected)[0], transcriptlib.SessionIntentMarker)
}

// mockIntentBannerAgent both writes SessionStart banners and receives context
// injection, as Claude Code and Codex do.
type mockIntentBannerAgent struct {
	mockContextInjectorAgent

	lastMessage string
}

var (
	_ agent.HookResponseWriter = (*mockIntentBannerAgent)(nil)
	_ agent.ContextInjector    = (*mockIntentBannerAgent)(nil)
)

func (m *mockIntentBannerAgent) WriteHookResponse(message string) error {
	m.lastMessage = message
	return nil
}

func newMockIntentBannerAgent(name types.AgentName) *mockIntentBannerAgent {
	ag := &mockIntentBannerAgent{mockContextInjectorAgent: *newMockContextInjectorAgent()}
	ag.name = name
	return ag
}

func sessionStartBanner(t *testing.T, ag agent.Agent, sessionID, responseMessage string) {
	t.Helper()
	require.NoError(t, handleLifecycleSessionStart(context.Background(), ag, &agent.Event{
		Type: agent.SessionStart, SessionID: sessionID, Timestamp: time.Now(), ResponseMessage: responseMessage,
	}))
}

const sessionIntentOptOutCommand = "entire configure --local --session-intent=false"

func TestHandleLifecycleSessionStart_SessionIntentBanner(t *testing.T) {
	tests := []struct {
		name       string
		settings   string // empty: no settings file
		agentName  types.AgentName
		injector   bool
		response   string
		env        map[string]string
		wantLine   bool
		singleLine bool
	}{
		{name: "claude, default on", agentName: agent.AgentNameClaudeCode, injector: true, wantLine: true},
		{name: "codex, default on, one line", agentName: agent.AgentNameCodex, injector: true, wantLine: true, singleLine: true},
		{name: "claude, turned off", settings: `{"enabled": true, "session_intent": false}`, agentName: agent.AgentNameClaudeCode, injector: true},
		{name: "agent without injection never asked", agentName: agent.AgentNameFactoryAIDroid},
		{name: "agent banner override keeps the line", agentName: agent.AgentNameClaudeCode, injector: true, response: "Custom banner.", wantLine: true},
		// Review and investigate sessions are never asked for an intent.
		{name: "review session", agentName: agent.AgentNameClaudeCode, injector: true, env: map[string]string{provenance.ReviewSession: "1", provenance.ReviewAgent: string(agent.AgentNameClaudeCode)}},
		{name: "investigate session", agentName: agent.AgentNameClaudeCode, injector: true, env: map[string]string{provenance.InvestigateSession: "1", provenance.InvestigateAgent: string(agent.AgentNameClaudeCode)}},
		{name: "review env for another agent", agentName: agent.AgentNameClaudeCode, injector: true, env: map[string]string{provenance.ReviewSession: "1", provenance.ReviewAgent: string(agent.AgentNameCodex)}, wantLine: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupStopTestRepo(t)
			for _, name := range []string{provenance.ReviewSession, provenance.ReviewAgent, provenance.InvestigateSession, provenance.InvestigateAgent} {
				t.Setenv(name, tt.env[name])
			}
			if tt.settings != "" {
				writeSettings(t, tt.settings)
			}
			sessionID := "test-intent-banner-" + strings.ReplaceAll(tt.name, " ", "-")

			var msg string
			if tt.injector {
				ag := newMockIntentBannerAgent(tt.agentName)
				sessionStartBanner(t, ag, sessionID, tt.response)
				msg = ag.lastMessage
			} else {
				ag := newMockHookResponseAgent()
				ag.name = tt.agentName
				sessionStartBanner(t, ag, sessionID, tt.response)
				msg = ag.lastMessage
			}

			require.NotEmpty(t, msg)
			require.Equal(t, tt.wantLine, strings.Contains(msg, "Session intent is on"), "banner: %q", msg)
			require.Equal(t, tt.wantLine, strings.Contains(msg, sessionIntentOptOutCommand), "banner: %q", msg)
			if tt.singleLine {
				require.NotContains(t, msg, "\n", "Codex banner must stay on one line")
			}
			if tt.response != "" {
				require.True(t, strings.HasPrefix(msg, tt.response), "banner: %q", msg)
			}
		})
	}
}
