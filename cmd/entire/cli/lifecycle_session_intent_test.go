package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/provenance"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	transcriptlib "github.com/entireio/cli/transcript"
	"github.com/stretchr/testify/require"
)

// A missing disable_session_intent key means on: a normal session is asked for its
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
		wantLine   bool
		singleLine bool
	}{
		{name: "claude, default on", agentName: agent.AgentNameClaudeCode, injector: true, wantLine: true},
		{name: "codex, default on, one line", agentName: agent.AgentNameCodex, injector: true, wantLine: true, singleLine: true},
		{name: "claude, turned off", settings: `{"enabled": true, "disable_session_intent": true}`, agentName: agent.AgentNameClaudeCode, injector: true},
		{name: "agent without injection never asked", agentName: agent.AgentNameFactoryAIDroid},
		{name: "agent banner override keeps the line", agentName: agent.AgentNameClaudeCode, injector: true, response: "Custom banner.", wantLine: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupStopTestRepo(t)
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

// launchMarkers are the env vars `entire review` and `entire investigate` set
// on the agents they start; every case clears them so the developer's own
// environment cannot leak in.
var launchMarkers = []string{
	provenance.ReviewSession, provenance.ReviewAgent, provenance.ReviewStartingSHA,
	provenance.InvestigateSession, provenance.InvestigateAgent, provenance.InvestigateStartingSHA, provenance.InvestigateRunID,
}

// The banner says intent is on exactly when the session's prompts will ask for
// one: SessionStart and TurnStart must make the same call about review and
// investigate sessions, through both hooks under one session ID.
func TestSessionIntent_BannerAndRequestAgree(t *testing.T) {
	claude := string(agent.AgentNameClaudeCode)
	tests := []struct {
		name string
		// markers returns the launch env for the session, given HEAD.
		markers func(head string) map[string]string
		// resumed runs a review turn before SessionStart, then drops the
		// markers, as when a recorded review is resumed by hand.
		resumed bool
		want    bool
	}{
		{name: "normal session", markers: func(string) map[string]string { return nil }, want: true},
		{name: "review session", markers: func(head string) map[string]string {
			return map[string]string{provenance.ReviewSession: "1", provenance.ReviewAgent: claude, provenance.ReviewStartingSHA: head}
		}},
		{name: "investigate session", markers: func(head string) map[string]string {
			return map[string]string{provenance.InvestigateSession: "1", provenance.InvestigateAgent: claude, provenance.InvestigateStartingSHA: head, provenance.InvestigateRunID: "0123456789ab"}
		}},
		{name: "review markers with a stale starting commit", markers: func(string) map[string]string {
			return map[string]string{provenance.ReviewSession: "1", provenance.ReviewAgent: claude, provenance.ReviewStartingSHA: strings.Repeat("0", 40)}
		}, want: true},
		{name: "review markers for another agent", markers: func(head string) map[string]string {
			return map[string]string{provenance.ReviewSession: "1", provenance.ReviewAgent: string(agent.AgentNameCodex), provenance.ReviewStartingSHA: head}
		}, want: true},
		{name: "resumed review without markers", markers: func(head string) map[string]string {
			return map[string]string{provenance.ReviewSession: "1", provenance.ReviewAgent: claude, provenance.ReviewStartingSHA: head}
		}, resumed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir and t.Setenv.
			sessionID := "test-intent-agree-" + strings.ReplaceAll(tt.name, " ", "-")
			setupContextInjectionRepo(t, sessionID, true)
			require.NoError(t, saveTrailsEnabledForRepo(context.Background(), false))
			writeSessionIntentSetting(t, true)
			wd, err := os.Getwd()
			require.NoError(t, err)
			markers := tt.markers(testutil.GetHeadHash(t, wd))
			for _, name := range launchMarkers {
				t.Setenv(name, markers[name])
			}
			ag := newMockIntentBannerAgent(agent.AgentNameClaudeCode)
			if tt.resumed {
				runContextInjectionTurn(t, &ag.mockContextInjectorAgent, sessionID)
				for _, name := range launchMarkers {
					t.Setenv(name, "")
				}
			}

			sessionStartBanner(t, ag, sessionID, "")
			*ag.injected = nil
			runContextInjectionTurn(t, &ag.mockContextInjectorAgent, sessionID)

			bannered := strings.Contains(ag.lastMessage, "Session intent is on")
			asked := len(*ag.injected) == 1 && strings.Contains((*ag.injected)[0], transcriptlib.SessionIntentMarker)
			require.Equal(t, tt.want, bannered, "banner: %q", ag.lastMessage)
			require.Equal(t, tt.want, asked, "injected: %q", *ag.injected)
		})
	}
}

// mockIntentHookReportingAgent is a banner-writing context injector that
// reports missing hooks from the repo's real Claude Code settings, as Claude
// Code does.
type mockIntentHookReportingAgent struct {
	*mockIntentBannerAgent
}

var _ agent.RequiredHooksReporter = (*mockIntentHookReportingAgent)(nil)

func (a *mockIntentHookReportingAgent) MissingRequiredHooks(ctx context.Context) bool {
	return (&claudecode.ClaudeCodeAgent{}).MissingRequiredHooks(ctx)
}

func (a *mockIntentHookReportingAgent) MissingSessionIntentHook(ctx context.Context) bool {
	return (&claudecode.ClaudeCodeAgent{}).MissingSessionIntentHook(ctx)
}

// A repo whose Claude Code hooks predate the one that catches the intent echo
// sends no intent. The banner must say so and point at the fix instead of
// claiming intent is shared, and prompts must stop asking for an echo nothing
// catches. Once the hook is back, both return to normal.
func TestSessionIntent_IntentHookMissing(t *testing.T) {
	// Cannot use t.Parallel() because we use t.Chdir() and t.Setenv().
	// Claude Code sets the launch directory for its hooks; clear it so a run
	// inside a Claude session answers for this repository.
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	ctx := context.Background()
	sessionID := "test-intent-hook-missing"
	setupContextInjectionRepo(t, sessionID, true)
	require.NoError(t, saveTrailsEnabledForRepo(ctx, false))
	writeSessionIntentSetting(t, true)
	wd, err := os.Getwd()
	require.NoError(t, err)
	removeClaudePostToolUseMatcher(t, installCurrentClaudeHooks(t, wd), "Bash")
	ag := &mockIntentHookReportingAgent{newMockIntentBannerAgent(agent.AgentNameClaudeCode)}

	sessionStartBanner(t, ag, sessionID, "")
	require.Contains(t, ag.lastMessage, "Session intent is on, but Claude Code can't send it until the missing hooks are added.")
	require.Contains(t, ag.lastMessage, "Run 'entire doctor' to add them.")
	require.NotContains(t, ag.lastMessage, sessionIntentOptOutCommand, "nothing is shared, so there is nothing to opt out of yet")

	runIntentTurn := func() []string {
		*ag.injected = nil
		contextInjectionTurns++
		require.NoError(t, handleLifecycleTurnStart(ctx, ag, &agent.Event{
			Type: agent.TurnStart, SessionID: sessionID, Prompt: fmt.Sprintf("hello %d", contextInjectionTurns), Timestamp: time.Now(),
		}))
		return *ag.injected
	}
	for _, text := range append(runIntentTurn(), runIntentTurn()...) {
		require.NotContains(t, text, transcriptlib.SessionIntentMarker, "no prompt may ask for an intent the hooks cannot catch")
	}

	installCurrentClaudeHooks(t, wd)
	injected := runIntentTurn()
	require.Len(t, injected, 1)
	require.Contains(t, injected[0], transcriptlib.SessionIntentMarker, "with the hook back, prompts ask again")
}
