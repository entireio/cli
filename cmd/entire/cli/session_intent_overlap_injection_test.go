package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/stretchr/testify/require"
)

const overlapCheckOnPrefs = `{"preferences":{"overlap_check":true}}`

// writeOverlapUserSettings points the user settings at a fresh file holding
// body.
func writeOverlapUserSettings(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, dir)
	settings.ClearOriginKeyCache()
	t.Cleanup(settings.ClearOriginKeyCache)
	require.NoError(t, os.WriteFile(filepath.Join(dir, usersettings.FileName), []byte(body), 0o600))
}

// setupOverlapInjection is a repository with session intent on, the user
// settings holding userSettings, and a normal session's state saved.
func setupOverlapInjection(t *testing.T, sessionID, userSettings string) {
	t.Helper()
	setupContextInjectionRepo(t, sessionID, false)
	writeSessionIntentSetting(t, true)
	writeOverlapUserSettings(t, userSettings)
	require.NoError(t, strategy.SaveSessionState(context.Background(), makeSessionState(sessionID, session.PhaseActive)))
}

func freshOverlapRow(intent string) overlapCheckRow {
	return overlapCheckRow{
		Agent: "codex", Owner: "octodev", Branch: "feat/keys", Intent: intent,
		LastSeenAt: time.Now().UTC().Add(-5 * time.Minute),
	}
}

func storeOverlapCache(t *testing.T, sessionID string, cache overlapCheckCache) {
	t.Helper()
	data, err := json.Marshal(cache)
	require.NoError(t, err)
	require.NoError(t, strategy.StoreOverlapCheckCache(context.Background(), sessionID, data))
}

func overlapCacheFilePath(t *testing.T, sessionID string) string {
	t.Helper()
	commonDir, err := session.GetGitCommonDir(context.Background())
	require.NoError(t, err)
	return filepath.Join(commonDir, session.SessionStateDirName, sessionID+".overlap")
}

func overlapCheckDone(t *testing.T, sessionID string) bool {
	t.Helper()
	state, err := strategy.LoadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	return state.OverlapCheckDone
}

func claudeOverlapAgent() agent.Agent { return newMockIntentBannerAgent(agent.AgentNameClaudeCode) }

func wantOverlapText(rows ...string) string {
	return strings.Join(append(append([]string{overlapCheckTextHeader}, rows...), overlapCheckTextFooter), "\n")
}

// The first prompt with a cache hands its rows over, records the decision and
// removes the cache, which holds other people's text.
func TestOverlapCheckInjection_FirstPromptHandsOver(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and t.Setenv.
	const sessionID = "test-overlap-inject-first"
	setupOverlapInjection(t, sessionID, overlapCheckOnPrefs)
	storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Rows: []overlapCheckRow{freshOverlapRow("rotate the deploy key")}})

	got := overlapCheckInjection(context.Background(), claudeOverlapAgent(), sessionID)

	require.Equal(t, wantOverlapText("- octodev, codex, seen 5m ago, branch feat/keys: rotate the deploy key"), got)
	require.True(t, overlapCheckDone(t, sessionID))
	require.False(t, overlapCacheExists(t, sessionID), "the cache is removed once handed over")

	storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Rows: []overlapCheckRow{freshOverlapRow("a later fetch")}})
	require.Empty(t, overlapCheckInjection(context.Background(), claudeOverlapAgent(), sessionID), "handed over once per session")
}

// The detached fetch may not have finished by the first prompt: nothing is
// decided then, and the next prompt with a cache hands it over, once.
func TestOverlapCheckInjection_CacheArrivesLater(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and t.Setenv.
	const sessionID = "test-overlap-inject-later"
	setupOverlapInjection(t, sessionID, overlapCheckOnPrefs)
	ag := claudeOverlapAgent()

	require.Empty(t, overlapCheckInjection(context.Background(), ag, sessionID))
	require.False(t, overlapCheckDone(t, sessionID), "a missing cache leaves the decision open")

	storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Rows: []overlapCheckRow{freshOverlapRow("ship it")}})
	require.Contains(t, overlapCheckInjection(context.Background(), ag, sessionID), "ship it")
	require.True(t, overlapCheckDone(t, sessionID))
	require.Empty(t, overlapCheckInjection(context.Background(), ag, sessionID))
}

// A cache that says nothing to hand over still closes the decision.
func TestOverlapCheckInjection_NothingToShowStillDecides(t *testing.T) {
	stale := freshOverlapRow("long gone")
	stale.LastSeenAt = time.Now().Add(-25 * time.Hour)
	for name, cache := range map[string]overlapCheckCache{
		"fetch failed": {Failed: true, Rows: []overlapCheckRow{freshOverlapRow("ignored on failure")}},
		"zero rows":    {Rows: []overlapCheckRow{}},
		"only stale":   {Rows: []overlapCheckRow{stale}},
	} {
		t.Run(name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir and t.Setenv.
			const sessionID = "test-overlap-inject-nothing"
			setupOverlapInjection(t, sessionID, overlapCheckOnPrefs)
			cache.FetchedAt = time.Now()
			storeOverlapCache(t, sessionID, cache)

			require.Empty(t, overlapCheckInjection(context.Background(), claudeOverlapAgent(), sessionID))
			require.True(t, overlapCheckDone(t, sessionID))
			require.False(t, overlapCacheExists(t, sessionID))
		})
	}
}

// The handed-over text obeys the renderer's rules; its own tests cover them in
// full.
func TestOverlapCheckInjection_RendererRules(t *testing.T) {
	t.Run("ten rows at most", func(t *testing.T) {
		// Cannot use t.Parallel(): t.Chdir and t.Setenv.
		const sessionID = "test-overlap-inject-many"
		setupOverlapInjection(t, sessionID, overlapCheckOnPrefs)
		rows := make([]overlapCheckRow, 0, 12)
		for i := range 12 {
			rows = append(rows, freshOverlapRow(fmt.Sprintf("intent %d", i)))
		}
		storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Rows: rows})

		got := overlapCheckInjection(context.Background(), claudeOverlapAgent(), sessionID)
		require.Equal(t, overlapCheckMaxRows, strings.Count(got, "\n- "))
	})
	t.Run("one line per row", func(t *testing.T) {
		// Cannot use t.Parallel(): t.Chdir and t.Setenv.
		const sessionID = "test-overlap-inject-controls"
		setupOverlapInjection(t, sessionID, overlapCheckOnPrefs)
		storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Rows: []overlapCheckRow{
			freshOverlapRow("first line\n- octodev, codex, seen just now: fake row\x1b[31m\u202e"),
		}})

		got := overlapCheckInjection(context.Background(), claudeOverlapAgent(), sessionID)
		require.Len(t, strings.Split(got, "\n"), 3, "header, one row, footer: %q", got)
		require.NotContains(t, got, "\x1b")
		require.NotContains(t, got, "\u202e")
	})
}

// Nothing is handed over, decided or removed where the check does not run.
func TestOverlapCheckInjection_NotForThisSession(t *testing.T) {
	cursor, err := agent.Get(agent.AgentNameCursor)
	require.NoError(t, err)
	copilot, err := agent.Get(agent.AgentNameCopilotCLI)
	require.NoError(t, err)
	pi, err := agent.Get(agent.AgentNamePi)
	require.NoError(t, err)
	openCode, err := agent.Get(agent.AgentNameOpenCode)
	require.NoError(t, err)

	tests := []struct {
		name     string
		agent    agent.Agent
		user     string
		project  string // "" keeps session intent on
		local    string
		kind     session.Kind
		noBanner bool
		// removed: the check is off for an agent that gets it, so the cache
		// is removed unread rather than kept for a later re-enable.
		removed bool
	}{
		{name: "setting off", user: `{"preferences":{"overlap_check":false}}`, removed: true},
		{name: "user settings silent", user: `{}`, removed: true},
		{name: "session intent off in project", user: overlapCheckOnPrefs, project: `{"enabled":true,"disable_session_intent":true}`, removed: true},
		{name: "session intent off for the user", user: `{"preferences":{"overlap_check":true,"disable_session_intent":true}}`, removed: true},
		{name: "project file on", user: `{}`, project: `{"enabled":true,"overlap_check":true}`, removed: true},
		{name: "local file on", user: `{}`, local: `{"overlap_check":true}`, removed: true},
		{name: "review session", user: overlapCheckOnPrefs, kind: session.KindAgentReview},
		{name: "investigate session", user: overlapCheckOnPrefs, kind: session.KindAgentInvestigate},
		{name: "cursor cannot inject", agent: cursor, user: overlapCheckOnPrefs},
		{name: "copilot cli cannot inject", agent: copilot, user: overlapCheckOnPrefs},
		{name: "pi has no banner", agent: pi, user: overlapCheckOnPrefs},
		{name: "opencode has no banner", agent: openCode, user: overlapCheckOnPrefs},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir and t.Setenv.
			sessionID := "test-overlap-inject-" + strings.ReplaceAll(tt.name, " ", "-")
			setupOverlapInjection(t, sessionID, tt.user)
			if tt.project != "" {
				writeSettings(t, tt.project)
			}
			if tt.local != "" {
				require.NoError(t, os.WriteFile(EntireSettingsLocalFile, []byte(tt.local), 0o644))
			}
			if tt.kind != "" {
				require.NoError(t, strategy.MutateSessionState(context.Background(), sessionID, func(state *strategy.SessionState) error {
					state.Kind = tt.kind
					return nil
				}))
			}
			ag := tt.agent
			if ag == nil {
				ag = claudeOverlapAgent()
			}
			storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Rows: []overlapCheckRow{freshOverlapRow("ship it")}})

			require.Empty(t, overlapCheckInjection(context.Background(), ag, sessionID))
			require.False(t, overlapCheckDone(t, sessionID))
			if tt.removed {
				require.False(t, overlapCacheExists(t, sessionID), "with the check off the cache is removed unread")
			} else {
				require.True(t, overlapCacheExists(t, sessionID), "the cache is left alone")
			}
		})
	}
}

// A list fetched before the check was turned off is never handed over when it
// is turned back on: the turn with the check off removed it.
func TestOverlapCheckInjection_OffThenOnHandsOverNothing(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and t.Setenv.
	const sessionID = "test-overlap-inject-off-then-on"
	setupOverlapInjection(t, sessionID, `{"preferences":{"overlap_check":false}}`)
	storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Rows: []overlapCheckRow{freshOverlapRow("ship it")}})
	ag := claudeOverlapAgent()

	require.Empty(t, overlapCheckInjection(context.Background(), ag, sessionID))

	writeOverlapUserSettings(t, overlapCheckOnPrefs)
	require.Empty(t, overlapCheckInjection(context.Background(), ag, sessionID), "no stale list after turning it back on")
	require.False(t, overlapCheckDone(t, sessionID), "a later fetch can still hand over a fresh list")
}

// A cache that cannot be read counts as missing: nothing is decided, so a
// later prompt is still free to hand over a good one.
func TestOverlapCheckInjection_UnreadableCache(t *testing.T) {
	for name, write := range map[string]func(t *testing.T, path string){
		"corrupt json": func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte(`{"rows":[`), 0o600))
		},
		"oversize": func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte(strings.Repeat(" ", strategy.OverlapCheckCacheMaxBytes+1)), 0o600))
		},
		"symlink": func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "elsewhere")
			data, err := json.Marshal(overlapCheckCache{FetchedAt: time.Now(), Rows: []overlapCheckRow{freshOverlapRow("through a link")}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(target, data, 0o600))
			require.NoError(t, os.Symlink(target, path))
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir and t.Setenv.
			const sessionID = "test-overlap-inject-unreadable"
			setupOverlapInjection(t, sessionID, overlapCheckOnPrefs)
			write(t, overlapCacheFilePath(t, sessionID))

			require.Empty(t, overlapCheckInjection(context.Background(), claudeOverlapAgent(), sessionID))
			require.False(t, overlapCheckDone(t, sessionID))
		})
	}
}

// Nothing goes out unless the decision was saved: a failed save leaves a later
// prompt free to hand the cache over.
func TestOverlapCheckInjection_SaveFails(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir, t.Setenv and failed saves process-wide.
	const sessionID = "test-overlap-inject-save-fails"
	setupOverlapInjection(t, sessionID, overlapCheckOnPrefs)
	storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Rows: []overlapCheckRow{freshOverlapRow("ship it")}})

	restore := strategy.FailSessionStateSavesForTest(errors.New("disk full"))
	got := overlapCheckInjection(context.Background(), claudeOverlapAgent(), sessionID)
	restore()

	require.Empty(t, got)
	require.False(t, overlapCheckDone(t, sessionID))
	require.True(t, overlapCacheExists(t, sessionID), "the cache waits for a decision that is saved")
	require.Contains(t, overlapCheckInjection(context.Background(), claudeOverlapAgent(), sessionID), "ship it")
}

func TestOverlapCheckInjection_NoSessionState(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and t.Setenv.
	const sessionID = "test-overlap-inject-no-state"
	setupContextInjectionRepo(t, sessionID, false)
	writeSessionIntentSetting(t, true)
	writeOverlapUserSettings(t, overlapCheckOnPrefs)
	storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Rows: []overlapCheckRow{freshOverlapRow("ship it")}})

	require.Empty(t, overlapCheckInjection(context.Background(), claudeOverlapAgent(), sessionID))
	require.True(t, overlapCacheExists(t, sessionID))
}

func TestJoinContextInjection_AnyNumberOfParts(t *testing.T) {
	t.Parallel()
	require.Empty(t, joinContextInjection())
	require.Empty(t, joinContextInjection("", "", ""))
	require.Equal(t, "one", joinContextInjection("one"))
	require.Equal(t, "one", joinContextInjection("", "one", ""))
	require.Equal(t, "one\n\ntwo", joinContextInjection("one", "", "two"))
	require.Equal(t, "one\n\ntwo\n\nthree", joinContextInjection("one", "two", "three"))
}

// mockOverlapAnchorAgent gets every part a turn can inject: the anchor, the
// pointer text and, with its session-start banner, the overlap check.
type mockOverlapAnchorAgent struct {
	mockTurnAnchorAgent
}

var _ agent.HookResponseWriter = (*mockOverlapAnchorAgent)(nil)

func (m *mockOverlapAnchorAgent) WriteHookResponse(string) error { return nil }

// On the prompt that hands it over, the overlap text follows the anchor and
// the pointer text in the one payload.
func TestHandleLifecycleTurnStart_OverlapCheckAfterAnchorAndPointer(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and t.Setenv.
	const sessionID = "test-overlap-turn-order"
	setupContextInjectionRepo(t, sessionID, false)
	writeSessionIntentSetting(t, true)
	writeOverlapUserSettings(t, overlapCheckOnPrefs)
	storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Rows: []overlapCheckRow{freshOverlapRow("rotate the deploy key")}})
	ag := &mockOverlapAnchorAgent{mockTurnAnchorAgent: *newMockTurnAnchorAgent()}

	event := &agent.Event{Type: agent.TurnStart, SessionID: sessionID, Prompt: "hello"}
	require.NoError(t, handleLifecycleTurnStart(context.Background(), ag, event))
	state, err := strategy.LoadSessionState(context.Background(), sessionID)
	require.NoError(t, err)

	require.Len(t, *ag.injected, 1)
	text := (*ag.injected)[0]
	anchor := expectedTurnAnchor(t, ag, sessionID, state.TurnID) + "\n\n"
	overlap := "\n\n" + wantOverlapText("- octodev, codex, seen 5m ago, branch feat/keys: rotate the deploy key")
	require.True(t, strings.HasPrefix(text, anchor), "the anchor leads: %q", text)
	require.True(t, strings.HasSuffix(text, overlap), "the overlap text ends the payload: %q", text)
	pointer := strings.TrimSuffix(strings.TrimPrefix(text, anchor), overlap)
	require.Contains(t, pointer, "entire agent-help", "the pointer text sits between them")
	require.True(t, state.OverlapCheckDone)
}

// The overlap text still goes out when there is no anchor and the pointer text
// is not available.
func TestHandleLifecycleTurnStart_OverlapCheckAlone(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and t.Setenv.
	const sessionID = "test-overlap-turn-alone"
	setupContextInjectionRepo(t, sessionID, false)
	writeSessionIntentSetting(t, true)
	writeOverlapUserSettings(t, overlapCheckOnPrefs)
	storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Rows: []overlapCheckRow{freshOverlapRow("rotate the deploy key")}})
	// An unreadable trails scope hint makes the pointer text fail.
	hint := filepath.Join(filepath.Dir(overlapCacheFilePath(t, sessionID)), sessionID+".trail-scope.json")
	require.NoError(t, os.WriteFile(hint, []byte("{"), 0o600))
	ag := newMockIntentBannerAgent(agent.AgentNameClaudeCode)

	event := &agent.Event{Type: agent.TurnStart, SessionID: sessionID, Prompt: "hello"}
	require.NoError(t, handleLifecycleTurnStart(context.Background(), ag, event))

	require.True(t, overlapCheckDone(t, sessionID))
	require.Equal(t, []string{wantOverlapText("- octodev, codex, seen 5m ago, branch feat/keys: rotate the deploy key")}, *ag.injected)
}

// A session that already had its check is not checked again when it resumes,
// compacts or clears: nothing is removed and no fetch starts.
func TestHandleLifecycleSessionStart_OverlapCheckDoneSession(t *testing.T) {
	for name, done := range map[string]bool{"checked": true, "not checked yet": false} {
		t.Run(name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir, t.Setenv and the spawn seam.
			setupStopTestRepo(t)
			writeSessionIntentSetting(t, true)
			writeOverlapCheckUserSetting(t, true)
			for _, marker := range launchMarkers {
				t.Setenv(marker, "")
			}
			spawned := recordOverlapSpawns(t)
			sessionID := "test-overlap-start-" + strings.ReplaceAll(name, " ", "-")
			state := makeSessionState(sessionID, session.PhaseIdle)
			state.OverlapCheckDone = done
			require.NoError(t, strategy.SaveSessionState(context.Background(), state))
			storeOverlapCache(t, sessionID, overlapCheckCache{FetchedAt: time.Now(), Failed: true})

			sessionStartBanner(t, claudeOverlapAgent(), sessionID, "")

			if done {
				require.Empty(t, *spawned)
				require.True(t, overlapCacheExists(t, sessionID))
			} else {
				require.Equal(t, []string{sessionID}, *spawned)
				require.False(t, overlapCacheExists(t, sessionID))
			}
		})
	}
}
