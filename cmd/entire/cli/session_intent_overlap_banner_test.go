package cli

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/provenance"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

const (
	overlapBannerFirstLine = "Overlap check is on: before planning, your agent reads other sessions' intents in this repo and stops if one looks like the same work."
	overlapBannerOptOut    = "To turn it off for yourself: entire configure --overlap-check=false"
)

// setupOverlapBanner is a repository with the given project and user settings,
// no launch markers from the developer's environment, and the fetch spawn
// recorded rather than run.
func setupOverlapBanner(t *testing.T, project, user string) {
	t.Helper()
	setupStopTestRepo(t)
	writeSettings(t, project)
	writeOverlapUserSettings(t, user)
	for _, name := range launchMarkers {
		t.Setenv(name, "")
	}
	recordOverlapSpawns(t)
}

// The banner says the check is on exactly for the sessions that get it, right
// after the session intent lines.
func TestHandleLifecycleSessionStart_OverlapCheckBanner(t *testing.T) {
	claude := string(agent.AgentNameClaudeCode)
	const intentOn = `{"enabled": true}`
	tests := []struct {
		name      string
		agentName types.AgentName
		project   string
		user      string
		local     string
		markers   func(head string) map[string]string
		want      bool
	}{
		{name: "claude code", agentName: agent.AgentNameClaudeCode, project: intentOn, user: overlapCheckOnPrefs, want: true},
		{name: "codex", agentName: agent.AgentNameCodex, project: intentOn, user: overlapCheckOnPrefs, want: true},
		{name: "turned off", agentName: agent.AgentNameClaudeCode, project: intentOn, user: `{"preferences":{"overlap_check":false}}`},
		{name: "off by default", agentName: agent.AgentNameClaudeCode, project: intentOn, user: `{}`},
		{name: "session intent off", agentName: agent.AgentNameClaudeCode, project: `{"enabled": true, "disable_session_intent": true}`, user: overlapCheckOnPrefs},
		{name: "project file cannot turn it on", agentName: agent.AgentNameClaudeCode, project: `{"enabled": true, "overlap_check": true}`, user: `{}`},
		{name: "local file cannot turn it on", agentName: agent.AgentNameClaudeCode, project: intentOn, user: `{}`, local: `{"overlap_check": true}`},
		{name: "project file turns it off", agentName: agent.AgentNameClaudeCode, project: `{"enabled": true, "overlap_check": false}`, user: overlapCheckOnPrefs},
		{name: "rejected user block", agentName: agent.AgentNameClaudeCode, project: intentOn, user: `{"preferences":{"overlap_check":true,"no_such_key":1}}`},
		{name: "review session", agentName: agent.AgentNameClaudeCode, project: intentOn, user: overlapCheckOnPrefs,
			markers: func(head string) map[string]string {
				return map[string]string{provenance.ReviewSession: "1", provenance.ReviewAgent: claude, provenance.ReviewStartingSHA: head}
			}},
		{name: "investigate session", agentName: agent.AgentNameClaudeCode, project: intentOn, user: overlapCheckOnPrefs,
			markers: func(head string) map[string]string {
				return map[string]string{provenance.InvestigateSession: "1", provenance.InvestigateAgent: claude, provenance.InvestigateStartingSHA: head, provenance.InvestigateRunID: "0123456789ab"}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir, t.Setenv and the spawn seam.
			setupOverlapBanner(t, tt.project, tt.user)
			if tt.local != "" {
				require.NoError(t, os.WriteFile(EntireSettingsLocalFile, []byte(tt.local), 0o644))
			}
			if tt.markers != nil {
				wd, err := os.Getwd()
				require.NoError(t, err)
				for name, value := range tt.markers(testutil.GetHeadHash(t, wd)) {
					t.Setenv(name, value)
				}
			}
			ag := newMockIntentBannerAgent(tt.agentName)

			sessionStartBanner(t, ag, "test-overlap-banner-"+strings.ReplaceAll(tt.name, " ", "-"), "")

			msg := ag.lastMessage
			require.NotEmpty(t, msg)
			require.Equal(t, tt.want, strings.Contains(msg, overlapBannerFirstLine), "banner: %q", msg)
			require.Equal(t, tt.want, strings.Contains(msg, overlapBannerOptOut), "banner: %q", msg)
			if !tt.want {
				return
			}
			if tt.agentName == agent.AgentNameCodex {
				require.NotContains(t, msg, "\n", "Codex banner must stay on one line")
				require.Contains(t, msg, " "+overlapBannerFirstLine+" "+overlapBannerOptOut)
			} else {
				require.Contains(t, msg, "\n  "+overlapBannerFirstLine+"\n  "+overlapBannerOptOut)
			}
			intentAt := strings.Index(msg, sessionIntentBannerLines[1])
			require.GreaterOrEqual(t, intentAt, 0, "banner: %q", msg)
			require.Greater(t, strings.Index(msg, overlapBannerFirstLine), intentAt, "the overlap lines follow the session intent lines: %q", msg)
		})
	}
}

// Like the rest of the banner, the overlap lines show once per session.
func TestHandleLifecycleSessionStart_OverlapCheckBannerOncePerSession(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir, t.Setenv and the spawn seam.
	setupOverlapBanner(t, `{"enabled": true}`, overlapCheckOnPrefs)
	const sessionID = "test-overlap-banner-once"
	ag := newMockIntentBannerAgent(agent.AgentNameClaudeCode)

	sessionStartBanner(t, ag, sessionID, "")
	require.Contains(t, ag.lastMessage, overlapBannerFirstLine)

	ag.lastMessage = ""
	sessionStartBanner(t, ag, sessionID, "")
	require.Empty(t, ag.lastMessage, "the banner shows once per session")

	sessionStartBanner(t, ag, sessionID+"-next", "")
	require.Contains(t, ag.lastMessage, overlapBannerFirstLine, "a new session sees it again")
}

// Agents that do not get the check never get its banner lines: those that
// inject but show no banner, and those that show a banner but cannot inject.
func TestOverlapCheckBannerSuffix_OnlyForCheckedAgents(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir, t.Setenv and the spawn seam.
	setupOverlapBanner(t, `{"enabled": true}`, overlapCheckOnPrefs)
	for _, name := range []types.AgentName{agent.AgentNamePi, agent.AgentNameOpenCode, agent.AgentNameFactoryAIDroid} {
		ag, err := agent.Get(name)
		require.NoError(t, err)
		require.Empty(t, overlapCheckBannerSuffix(context.Background(), ag, "test-overlap-banner-"+string(name)), "agent %s", name)
	}
	claudeCode, err := agent.Get(agent.AgentNameClaudeCode)
	require.NoError(t, err)
	require.Equal(t, "\n  "+overlapBannerFirstLine+"\n  "+overlapBannerOptOut,
		overlapCheckBannerSuffix(context.Background(), claudeCode, "test-overlap-banner-claude"))

	droid := newMockHookResponseAgent()
	droid.name = agent.AgentNameFactoryAIDroid
	sessionStartBanner(t, droid, "test-overlap-banner-droid-hook", "")
	require.NotEmpty(t, droid.lastMessage)
	require.NotContains(t, droid.lastMessage, overlapBannerFirstLine)
}
