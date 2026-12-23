package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/provenance"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/stretchr/testify/require"
)

// overlapCheckMaxRows is how many other sessions one check shows when
// overlap_check_max_sessions is unset.
const overlapCheckMaxRows = settings.DefaultOverlapCheckMaxSessions

var overlapNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func overlapRow(sessionID, intent string, seenAgo time.Duration) sessionIntentRow {
	return sessionIntentRow{
		Agent: "claude-code", SessionID: sessionID, Intent: intent, Branch: "feat/" + sessionID,
		LastSeenAt: overlapNow.Add(-seenAgo),
	}
}

func overlapIntents(rows []overlapCheckRow) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Intent)
	}
	return out
}

// The check shows what other recent sessions are doing: never the starting
// session itself, nothing without an intent, nothing not seen in the last
// day, newest first, ten at most.
func TestOverlapRows_Filter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		rows []sessionIntentRow
		want []string
	}{
		{name: "own row dropped", rows: []sessionIntentRow{
			overlapRow("me", "mine", time.Minute), overlapRow("other", "theirs", time.Minute),
		}, want: []string{"theirs"}},
		{name: "older than a day dropped", rows: []sessionIntentRow{
			overlapRow("a", "stale", 24*time.Hour+time.Second), overlapRow("b", "fresh", 23*time.Hour),
		}, want: []string{"fresh"}},
		{name: "exactly one day kept", rows: []sessionIntentRow{overlapRow("a", "edge", 24*time.Hour)}, want: []string{"edge"}},
		{name: "idle for hours kept", rows: []sessionIntentRow{overlapRow("a", "earlier today", 2*time.Hour)}, want: []string{"earlier today"}},
		{name: "zero last seen dropped", rows: []sessionIntentRow{{Agent: "codex", SessionID: "a", Intent: "never seen"}}, want: []string{}},
		{name: "future within the skew bound kept", rows: []sessionIntentRow{overlapRow("a", "skewed", -overlapCheckMaxClockSkew)}, want: []string{"skewed"}},
		{name: "future beyond the skew bound dropped", rows: []sessionIntentRow{overlapRow("a", "from the future", -overlapCheckMaxClockSkew-time.Second)}, want: []string{}},
		{name: "empty and whitespace intents dropped", rows: []sessionIntentRow{
			overlapRow("a", "", time.Minute), overlapRow("b", " \t\n", time.Minute), overlapRow("c", "real", time.Minute),
		}, want: []string{"real"}},
		{name: "newest first, ties keep list order", rows: []sessionIntentRow{
			overlapRow("a", "older", 30*time.Minute), overlapRow("b", "tie one", time.Minute),
			overlapRow("c", "tie two", time.Minute), overlapRow("d", "newest", 0),
		}, want: []string{"newest", "tie one", "tie two", "older"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, overlapIntents(overlapRows(tt.rows, "me", "", overlapNow, overlapCheckMaxRows)))
		})
	}
}

func ownedOverlapRow(sessionID, intent, accountID string, seenAgo time.Duration) sessionIntentRow {
	row := overlapRow(sessionID, intent, seenAgo)
	row.Owner = &sessionIntentOwner{AccountID: accountID, Username: "user-" + accountID}
	return row
}

// The caller's own other sessions are dropped by account, and only when both
// accounts are known.
func TestOverlapRows_DropsTheCallersOwnSessions(t *testing.T) {
	t.Parallel()
	rows := []sessionIntentRow{
		ownedOverlapRow("mine-1", "my other tab", "01ME", time.Minute),
		ownedOverlapRow("theirs", "teammate work", "01THEM", 2*time.Minute),
		overlapRow("no-owner", "owner not named", 3*time.Minute),
		ownedOverlapRow("no-account", "owner without account", "", 4*time.Minute),
		ownedOverlapRow("mine-2", "my older tab", "01ME", 5*time.Minute),
	}
	tests := []struct {
		name string
		self string
		want []string
	}{
		{name: "own sessions dropped", self: "01ME", want: []string{"teammate work", "owner not named", "owner without account"}},
		{name: "unknown caller keeps every row", self: "", want: []string{"my other tab", "teammate work", "owner not named", "owner without account", "my older tab"}},
		{name: "match is exact", self: "01me", want: []string{"my other tab", "teammate work", "owner not named", "owner without account", "my older tab"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, overlapIntents(overlapRows(rows, "me", tt.self, overlapNow, overlapCheckMaxRows)))
		})
	}
}

// Own sessions are dropped before the row limit, so they never take a
// teammate's place.
func TestOverlapRows_OwnSessionsTakeNoSlot(t *testing.T) {
	t.Parallel()
	rows := make([]sessionIntentRow, 0, 4)
	for i := range 3 {
		rows = append(rows, ownedOverlapRow(fmt.Sprintf("mine-%d", i), fmt.Sprintf("mine %d", i), "01ME", time.Duration(i)*time.Minute))
	}
	rows = append(rows, ownedOverlapRow("theirs", "teammate work", "01THEM", time.Hour))
	require.Equal(t, []string{"teammate work"}, overlapIntents(overlapRows(rows, "me", "01ME", overlapNow, 1)))
}

func TestOverlapRows_KeepsTheTenNewest(t *testing.T) {
	t.Parallel()
	var rows []sessionIntentRow
	for i := range 14 {
		rows = append(rows, overlapRow(fmt.Sprintf("s%d", i), fmt.Sprintf("intent %d", i), time.Duration(14-i)*time.Minute))
	}
	got := overlapRows(rows, "me", "", overlapNow, overlapCheckMaxRows)
	require.Len(t, got, overlapCheckMaxRows)
	require.Equal(t, "intent 13", got[0].Intent)
	require.Equal(t, "intent 4", got[9].Intent)
}

// The number of rows kept follows the configured count, and the largest
// count's worth of rows, every field at its limit, fits in the cache.
func TestOverlapRows_ConfiguredCount(t *testing.T) {
	t.Parallel()
	var rows []sessionIntentRow
	for i := range 60 {
		rows = append(rows, overlapRow(fmt.Sprintf("s%d", i), fmt.Sprintf("intent %d", i), time.Duration(i)*time.Second))
	}
	require.Len(t, overlapRows(rows, "me", "", overlapNow, 3), 3)
	require.Len(t, overlapRows(rows, "me", "", overlapNow, settings.MaxOverlapCheckMaxSessions), settings.MaxOverlapCheckMaxSessions)

	// Every field long and made of a rune JSON escapes as \u0001.
	worst := strings.Repeat("\u0001", 1000)
	for i := range rows {
		rows[i].Agent, rows[i].Branch = worst, worst
		rows[i].Intent = "i" + worst
		rows[i].Owner = &sessionIntentOwner{DisplayName: worst}
	}
	kept := overlapRows(rows, "me", "", overlapNow, settings.MaxOverlapCheckMaxSessions)
	require.Len(t, kept, settings.MaxOverlapCheckMaxSessions)
	data, err := json.Marshal(overlapCheckCache{FetchedAt: overlapNow, Rows: kept})
	require.NoError(t, err)
	require.Less(t, len(data), strategy.OverlapCheckCacheMaxBytes/2, "the largest cache stays well under the cap")
}

// An intent that cleans to nothing takes no slot: newer rows of only
// invisible runes must not crowd a real one out of the ten, then vanish when
// the text is rendered.
func TestOverlapRows_InvisibleIntentsTakeNoSlot(t *testing.T) {
	t.Parallel()
	invisible := []string{"\u200b\u200d", "\u2060\ufeff", "\u00ad", "\u202e\u2066", "\U000E0041", "\u034f", "\u3164", "\ufe0f", "\u2800", "\U000E0100"}
	var rows []sessionIntentRow
	for i := range overlapCheckMaxRows {
		rows = append(rows, overlapRow(fmt.Sprintf("hidden-%d", i), invisible[i%len(invisible)], time.Duration(i)*time.Second))
	}
	rows = append(rows, overlapRow("real", "rotate the deploy key", 30*time.Minute))

	got := overlapRows(rows, "me", "", overlapNow, overlapCheckMaxRows)

	require.Equal(t, []string{"rotate the deploy key"}, overlapIntents(got))
	text := overlapCheckInjectionText(got, overlapNow, overlapCheckMaxRows)
	require.Contains(t, text, ": rotate the deploy key\n")
}

// A row keeps what the check shows and nothing else: no session ID, and one
// owner name chosen now.
func TestOverlapRows_RowContents(t *testing.T) {
	t.Parallel()
	row := overlapRow("other", "ship it", time.Minute)
	row.IntentAt = overlapNow.Add(-time.Hour)
	row.Owner = &sessionIntentOwner{Username: "octodev"}
	got := overlapRows([]sessionIntentRow{row}, "me", "", overlapNow, overlapCheckMaxRows)
	require.Equal(t, []overlapCheckRow{{
		Agent: "claude-code", Owner: "octodev", Branch: "feat/other", Intent: "ship it", LastSeenAt: row.LastSeenAt,
	}}, got)
	data, err := json.Marshal(got[0])
	require.NoError(t, err)
	require.NotContains(t, string(data), "session_id", "the other session's ID is not kept")
}

// The owner is the GitHub login, then the Entire username, then the display
// name. Other providers' handles are never used: an SSO handle is an email.
func TestOverlapOwner(t *testing.T) {
	t.Parallel()
	gh := func(handle string, primary bool) sessionIntentOwnerHandle {
		return sessionIntentOwnerHandle{Provider: providerGitHub, Handle: handle, IsPrimary: primary}
	}
	sso := sessionIntentOwnerHandle{Provider: "workos", Handle: "pat@corp.example", IsPrimary: true}
	tests := []struct {
		name  string
		owner *sessionIntentOwner
		want  string
	}{
		{name: "no owner", owner: nil, want: ""},
		{name: "empty owner", owner: &sessionIntentOwner{}, want: ""},
		{name: "github primary handle first", owner: &sessionIntentOwner{
			Username: "octodev", DisplayName: "Octo Dev", Handles: []sessionIntentOwnerHandle{gh("old-login", false), gh("octo-dev", true)},
		}, want: "octo-dev"},
		{name: "non-primary github handle", owner: &sessionIntentOwner{
			Username: "octodev", Handles: []sessionIntentOwnerHandle{sso, gh("octo-dev", false)},
		}, want: "octo-dev"},
		{name: "username only", owner: &sessionIntentOwner{Username: "octodev"}, want: "octodev"},
		{name: "display name only", owner: &sessionIntentOwner{DisplayName: "Pat Lee"}, want: "Pat Lee"},
		{name: "sso handle never used", owner: &sessionIntentOwner{DisplayName: "Pat Lee", Handles: []sessionIntentOwnerHandle{sso}}, want: "Pat Lee"},
		{name: "sso handle alone gives nothing", owner: &sessionIntentOwner{Handles: []sessionIntentOwnerHandle{sso}}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, overlapOwner(tt.owner))
		})
	}
}

// The check can stop a session, so it runs only where the person can be told
// at session start: agents that both inject context and show a banner.
func TestOverlapCheckAgent(t *testing.T) {
	t.Parallel()
	for name, want := range map[types.AgentName]bool{
		agent.AgentNameClaudeCode:     true,
		agent.AgentNameCodex:          true,
		agent.AgentNamePi:             false,
		agent.AgentNameOpenCode:       false,
		agent.AgentNameFactoryAIDroid: false,
	} {
		t.Run(string(name), func(t *testing.T) {
			t.Parallel()
			ag, err := agent.Get(name)
			require.NoError(t, err)
			require.Equal(t, want, overlapCheckAgent(ag))
		})
	}
}

// writeOverlapCheckUserSetting points the user settings at a fresh file with
// overlap_check set to on. Only the person's own settings can turn it on.
func writeOverlapCheckUserSetting(t *testing.T, on bool) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, dir)
	settings.ClearOriginKeyCache()
	t.Cleanup(settings.ClearOriginKeyCache)
	body := fmt.Sprintf(`{"preferences":{"overlap_check":%t}}`, on)
	require.NoError(t, os.WriteFile(filepath.Join(dir, usersettings.FileName), []byte(body), 0o600))
}

// recordOverlapSpawns replaces the fetch spawn with a recorder.
func recordOverlapSpawns(t *testing.T) *[]string {
	t.Helper()
	var spawned []string
	spawn := overlapCheckSpawn
	overlapCheckSpawn = func(_, sessionID string) { spawned = append(spawned, sessionID) }
	t.Cleanup(func() { overlapCheckSpawn = spawn })
	return &spawned
}

func overlapCacheExists(t *testing.T, sessionID string) bool {
	t.Helper()
	_, found, err := strategy.LoadOverlapCheckCache(context.Background(), sessionID)
	require.NoError(t, err)
	return found
}

// Session start starts the fetch for an eligible agent in a normal session
// with the check on, once, after removing what a previous start left.
func TestHandleLifecycleSessionStart_OverlapCheckSpawn(t *testing.T) {
	claude := string(agent.AgentNameClaudeCode)
	tests := []struct {
		name         string
		agent        func() agent.Agent
		overlapCheck bool
		intentOff    bool
		markers      func(head string) map[string]string
		want         bool
	}{
		{name: "claude code", agent: func() agent.Agent { return newMockIntentBannerAgent(agent.AgentNameClaudeCode) }, overlapCheck: true, want: true},
		{name: "codex", agent: func() agent.Agent { return newMockIntentBannerAgent(agent.AgentNameCodex) }, overlapCheck: true, want: true},
		{name: "setting off", agent: func() agent.Agent { return newMockIntentBannerAgent(agent.AgentNameClaudeCode) }},
		{name: "session intent off", agent: func() agent.Agent { return newMockIntentBannerAgent(agent.AgentNameClaudeCode) }, overlapCheck: true, intentOff: true},
		{name: "injects without a banner", agent: func() agent.Agent {
			ag := newMockContextInjectorAgent()
			ag.name = agent.AgentNamePi
			return ag
		}, overlapCheck: true},
		{name: "banner without injection", agent: func() agent.Agent {
			ag := newMockHookResponseAgent()
			ag.name = agent.AgentNameFactoryAIDroid
			return ag
		}, overlapCheck: true},
		{name: "review session", agent: func() agent.Agent { return newMockIntentBannerAgent(agent.AgentNameClaudeCode) }, overlapCheck: true,
			markers: func(head string) map[string]string {
				return map[string]string{provenance.ReviewSession: "1", provenance.ReviewAgent: claude, provenance.ReviewStartingSHA: head}
			}},
		{name: "investigate session", agent: func() agent.Agent { return newMockIntentBannerAgent(agent.AgentNameClaudeCode) }, overlapCheck: true,
			markers: func(head string) map[string]string {
				return map[string]string{provenance.InvestigateSession: "1", provenance.InvestigateAgent: claude, provenance.InvestigateStartingSHA: head, provenance.InvestigateRunID: "0123456789ab"}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir, t.Setenv and the spawn seam.
			setupStopTestRepo(t)
			writeSessionIntentSetting(t, !tt.intentOff)
			writeOverlapCheckUserSetting(t, tt.overlapCheck)
			wd, err := os.Getwd()
			require.NoError(t, err)
			var markers map[string]string
			if tt.markers != nil {
				markers = tt.markers(testutil.GetHeadHash(t, wd))
			}
			for _, name := range launchMarkers {
				t.Setenv(name, markers[name])
			}
			spawned := recordOverlapSpawns(t)
			sessionID := "test-overlap-spawn-" + strings.ReplaceAll(tt.name, " ", "-")
			require.NoError(t, strategy.StoreOverlapCheckCache(context.Background(), sessionID, []byte(`{"failed":true}`)))

			sessionStartBanner(t, tt.agent(), sessionID, "")

			if tt.want {
				require.Equal(t, []string{sessionID}, *spawned)
				require.False(t, overlapCacheExists(t, sessionID), "a previous start's cache is removed before the fetch")
			} else {
				require.Empty(t, *spawned)
				require.True(t, overlapCacheExists(t, sessionID), "no fetch, nothing removed")
			}
		})
	}
}

// An invalid session ID fails SessionStart before any fetch starts.
func TestHandleLifecycleSessionStart_OverlapCheckInvalidSessionID(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir, t.Setenv and the spawn seam.
	setupStopTestRepo(t)
	writeSessionIntentSetting(t, true)
	writeOverlapCheckUserSetting(t, true)
	spawned := recordOverlapSpawns(t)

	err := handleLifecycleSessionStart(context.Background(), newMockIntentBannerAgent(agent.AgentNameClaudeCode), &agent.Event{
		Type: agent.SessionStart, SessionID: "../escape", Timestamp: time.Now(),
	})
	require.Error(t, err)
	require.Empty(t, *spawned)
}

// overlapFetchRepo is a repository on github.com/acme/widgets with session
// intent and the overlap check on.
func overlapFetchRepo(t *testing.T) {
	t.Helper()
	setupStopTestRepo(t)
	wd, err := os.Getwd()
	require.NoError(t, err)
	testutil.RunGit(t, wd, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	writeSessionIntentSetting(t, true)
	writeOverlapCheckUserSetting(t, true)
}

// stubOverlapClient routes the repository client to open, recording how many
// times it was asked.
func stubOverlapClient(t *testing.T, open func() (*api.Client, string, error)) *atomic.Int32 {
	t.Helper()
	var opened atomic.Int32
	old := newTrailAPIClient
	newTrailAPIClient = func(context.Context, bool, string, string, string) (*api.Client, string, error) {
		opened.Add(1)
		return open()
	}
	t.Cleanup(func() { newTrailAPIClient = old })
	return &opened
}

// overlapListServer serves the session intent list with status, and rows on
// a 200.
func overlapListServer(t *testing.T, status int, rows []map[string]any) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sessionIntentsPath("repo-1") {
			http.NotFound(w, r)
			return
		}
		if status != http.StatusOK {
			http.Error(w, `{"error":"nope"}`, status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"session_intents": rows}); err != nil {
			t.Errorf("encode list: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func clientFor(server *httptest.Server) func() (*api.Client, string, error) {
	return func() (*api.Client, string, error) {
		return api.NewClientWithBaseURL("token", server.URL), "repo-1", nil
	}
}

// readOverlapCache reads the cache the fetch wrote for overlapFetchSession.
func readOverlapCache(t *testing.T) overlapCheckCache {
	t.Helper()
	data, found, err := strategy.LoadOverlapCheckCache(context.Background(), overlapFetchSession)
	require.NoError(t, err)
	require.True(t, found, "a cache was written")
	var cache overlapCheckCache
	require.NoError(t, json.Unmarshal(data, &cache))
	return cache
}

const overlapFetchSession = "2026-12-18-overlap-fetch"

func TestRunFetchSessionIntentOverlap_Success(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir, t.Setenv and the client seam.
	overlapFetchRepo(t)
	now := time.Now().UTC()
	server := overlapListServer(t, http.StatusOK, []map[string]any{
		{"agent": "claude-code", "session_id": overlapFetchSession, "intent": "my own", "last_seen_at": now.Format(time.RFC3339)},
		{"agent": "codex", "session_id": "other-1", "intent": "rotate the deploy key", "branch": "ops/keys",
			"last_seen_at": now.Add(-2 * time.Minute).Format(time.RFC3339),
			"owner":        map[string]any{"username": "samkeys", "handles": []any{map[string]any{"provider": "github", "handle": "sam-keys", "is_primary": true}}}},
		{"agent": "pi", "session_id": "other-2", "intent": "long gone", "last_seen_at": now.Add(-25 * time.Hour).Format(time.RFC3339)},
	})
	stubOverlapClient(t, clientFor(server))
	before := time.Now()

	require.NoError(t, runFetchSessionIntentOverlap(context.Background(), overlapFetchSession, true))

	cache := readOverlapCache(t)
	require.False(t, cache.Failed)
	require.False(t, cache.FetchedAt.Before(before.Truncate(time.Second)))
	require.Equal(t, time.UTC, cache.FetchedAt.Location())
	require.Len(t, cache.Rows, 1)
	require.Equal(t, "codex", cache.Rows[0].Agent)
	require.Equal(t, "sam-keys", cache.Rows[0].Owner)
	require.Equal(t, "ops/keys", cache.Rows[0].Branch)
	require.Equal(t, "rotate the deploy key", cache.Rows[0].Intent)
}

// The caller's own other sessions are recognised by the sub claim of the
// bearer the list was read with, which entire-api returns as the owner's
// account_id. A bearer whose claims cannot be read drops nothing.
func TestRunFetchSessionIntentOverlap_OwnSessions(t *testing.T) {
	// Cannot use t.Parallel() on subtests: t.Chdir, t.Setenv and the client seam.
	now := time.Now().UTC()
	rows := []map[string]any{
		{"agent": "claude-code", "session_id": "my-other-tab", "intent": "my other tab", "last_seen_at": now.Format(time.RFC3339),
			"owner": map[string]any{"account_id": "01MYACCOUNT", "username": "me"}},
		{"agent": "codex", "session_id": "teammate", "intent": "teammate work", "last_seen_at": now.Add(-time.Minute).Format(time.RFC3339),
			"owner": map[string]any{"account_id": "01TEAMMATE", "username": "sam"}},
	}
	tests := []struct {
		name   string
		bearer string
		want   []string
	}{
		{name: "own account dropped", bearer: makeJWT(t, `{"alg":"RS256"}`, `{"sub":"01MYACCOUNT"}`), want: []string{"teammate work"}},
		{name: "unreadable bearer keeps all", bearer: "opaque-token", want: []string{"my other tab", "teammate work"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overlapFetchRepo(t)
			server := overlapListServer(t, http.StatusOK, rows)
			stubOverlapClient(t, func() (*api.Client, string, error) {
				return api.NewClientWithBaseURL(tt.bearer, server.URL), "repo-1", nil
			})

			require.NoError(t, runFetchSessionIntentOverlap(context.Background(), overlapFetchSession, true))

			cache := readOverlapCache(t)
			require.False(t, cache.Failed)
			require.Equal(t, tt.want, overlapIntents(cache.Rows))
		})
	}
}

func TestRunFetchSessionIntentOverlap_NoRows(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir, t.Setenv and the client seam.
	overlapFetchRepo(t)
	stubOverlapClient(t, clientFor(overlapListServer(t, http.StatusOK, nil)))

	require.NoError(t, runFetchSessionIntentOverlap(context.Background(), overlapFetchSession, true))

	cache := readOverlapCache(t)
	require.False(t, cache.Failed)
	require.Empty(t, cache.Rows)
}

// Whatever keeps the list from arriving, the cache says the fetch failed,
// without the reason, and the detached child exits 0.
func TestRunFetchSessionIntentOverlap_Failures(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	tests := []struct {
		name   string
		origin string // "" keeps github.com/acme/widgets; "none" removes it
		open   func(t *testing.T) func() (*api.Client, string, error)
	}{
		{name: "not logged in", open: func(*testing.T) func() (*api.Client, string, error) {
			return func() (*api.Client, string, error) { return nil, "", auth.ErrNotLoggedIn }
		}},
		{name: "repository not onboarded", open: func(*testing.T) func() (*api.Client, string, error) {
			return func() (*api.Client, string, error) { return nil, "", errRepoNotOnboarded }
		}},
		{name: "no origin", origin: "none"},
		{name: "unsupported forge", origin: "https://gitlab.com/acme/widgets.git"},
		{name: "server without session intents", open: func(t *testing.T) func() (*api.Client, string, error) {
			return clientFor(overlapListServer(t, http.StatusNotFound, nil))
		}},
		{name: "api error", open: func(t *testing.T) func() (*api.Client, string, error) {
			return clientFor(overlapListServer(t, http.StatusInternalServerError, nil))
		}},
		{name: "network error", open: func(*testing.T) func() (*api.Client, string, error) { return clientFor(closed) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir, t.Setenv and the client seam.
			overlapFetchRepo(t)
			wd, err := os.Getwd()
			require.NoError(t, err)
			switch tt.origin {
			case "":
			case "none":
				testutil.RunGit(t, wd, "remote", "remove", "origin")
			default:
				testutil.RunGit(t, wd, "remote", "set-url", "origin", tt.origin)
			}
			open := func() (*api.Client, string, error) {
				return nil, "", errors.New("client opened for an origin it should not be")
			}
			if tt.open != nil {
				open = tt.open(t)
			}
			stubOverlapClient(t, open)

			require.NoError(t, runFetchSessionIntentOverlap(context.Background(), overlapFetchSession, true))

			cache := readOverlapCache(t)
			require.True(t, cache.Failed)
			require.Empty(t, cache.Rows)
			require.False(t, cache.FetchedAt.IsZero())
		})
	}
}

// A fetch cut off mid-request, as by its deadline, still records that it
// failed.
func TestRunFetchSessionIntentOverlap_CutOffMidRequest(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir, t.Setenv and the client seam.
	overlapFetchRepo(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	stubOverlapClient(t, clientFor(server))

	require.NoError(t, runFetchSessionIntentOverlap(ctx, overlapFetchSession, true))

	cache := readOverlapCache(t)
	require.True(t, cache.Failed)
	require.Empty(t, cache.Rows)
}

// The setting is read again when the fetch runs: one turned off since the
// spawn writes nothing and asks nothing.
func TestRunFetchSessionIntentOverlap_TurnedOffSinceSpawn(t *testing.T) {
	for name, turnOff := range map[string]func(t *testing.T){
		"overlap check off":  func(t *testing.T) { writeOverlapCheckUserSetting(t, false) },
		"session intent off": func(t *testing.T) { writeSessionIntentSetting(t, false) },
		"entire disabled":    func(t *testing.T) { writeSettings(t, `{"enabled": false}`) },
	} {
		t.Run(name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir, t.Setenv and the client seam.
			overlapFetchRepo(t)
			turnOff(t)
			opened := stubOverlapClient(t, clientFor(overlapListServer(t, http.StatusOK, nil)))

			require.NoError(t, runFetchSessionIntentOverlap(context.Background(), overlapFetchSession, true))

			require.False(t, overlapCacheExists(t, overlapFetchSession))
			require.Zero(t, opened.Load())
		})
	}
}

// Without --insecure-http-auth a plain-HTTP API override is refused before
// any request, and the cache records a failed fetch, so the first prompt
// decides the session rather than leaving it waiting for a cache forever.
func TestRunFetchSessionIntentOverlap_InsecureOverrideRefused(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir, t.Setenv and the client seam.
	overlapFetchRepo(t)
	require.NoError(t, strategy.SaveSessionState(context.Background(), makeSessionState(overlapFetchSession, session.PhaseActive)))
	t.Setenv(api.BaseURLEnvVar, "http://127.0.0.1:1")
	opened := stubOverlapClient(t, clientFor(overlapListServer(t, http.StatusOK, nil)))

	require.NoError(t, runFetchSessionIntentOverlap(context.Background(), overlapFetchSession, false))

	cache := readOverlapCache(t)
	require.True(t, cache.Failed)
	require.Empty(t, cache.Rows)
	require.False(t, cache.FetchedAt.IsZero())
	require.Zero(t, opened.Load())

	require.Empty(t, overlapCheckInjection(context.Background(), claudeOverlapAgent(), overlapFetchSession))
	require.True(t, overlapCheckDone(t, overlapFetchSession), "a refused fetch is a decided failure")
	require.False(t, overlapCacheExists(t, overlapFetchSession))
}

// A session already decided, as by an earlier start before a resume, gets no
// cache: it would leave other people's text on disk that nothing removes. A
// session with no state yet, or one still undecided, gets its cache.
func TestRunFetchSessionIntentOverlap_DecidedSessionGetsNoCache(t *testing.T) {
	tests := []struct {
		name      string
		state     bool
		done      bool
		wantCache bool
	}{
		{name: "no state yet", wantCache: true},
		{name: "undecided", state: true, wantCache: true},
		{name: "decided", state: true, done: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir, t.Setenv and the client seam.
			overlapFetchRepo(t)
			if tt.state {
				state := makeSessionState(overlapFetchSession, session.PhaseActive)
				state.OverlapCheckDone = tt.done
				require.NoError(t, strategy.SaveSessionState(context.Background(), state))
			}
			stubOverlapClient(t, clientFor(overlapListServer(t, http.StatusOK, []map[string]any{
				{"agent": "codex", "session_id": "other-1", "intent": "rotate the deploy key", "last_seen_at": time.Now().UTC().Format(time.RFC3339)},
			})))

			require.NoError(t, runFetchSessionIntentOverlap(context.Background(), overlapFetchSession, true))

			require.Equal(t, tt.wantCache, overlapCacheExists(t, overlapFetchSession))
		})
	}
}

// A prompt that hands over another fetch's cache between this fetch's
// "already decided" check and its write leaves nothing behind: the fetch
// checks again after writing and removes its own cache.
func TestRunFetchSessionIntentOverlap_DecidedDuringWriteLeavesNoCache(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir, t.Setenv and the client and write seams.
	overlapFetchRepo(t)
	require.NoError(t, strategy.SaveSessionState(context.Background(), makeSessionState(overlapFetchSession, session.PhaseActive)))
	stubOverlapClient(t, clientFor(overlapListServer(t, http.StatusOK, []map[string]any{
		{"agent": "codex", "session_id": "other-1", "intent": "rotate the deploy key", "last_seen_at": time.Now().UTC().Format(time.RFC3339)},
	})))
	write := overlapCheckWriteCache
	t.Cleanup(func() { overlapCheckWriteCache = write })
	overlapCheckWriteCache = func(ctx context.Context, sessionID string, cache overlapCheckCache) {
		// Another fetch's cache is handed over just before this write.
		require.NoError(t, strategy.MutateSessionState(ctx, sessionID, func(state *strategy.SessionState) error {
			state.OverlapCheckDone = true
			return nil
		}))
		write(ctx, sessionID, cache)
	}

	require.NoError(t, runFetchSessionIntentOverlap(context.Background(), overlapFetchSession, true))

	require.False(t, overlapCacheExists(t, overlapFetchSession), "a cache written after the decision is removed")
}

// overlapTestLogger returns a context logging at debug level to a file, and a
// function that closes the logger and returns everything it wrote.
func overlapTestLogger(t *testing.T) (context.Context, func() string) {
	t.Helper()
	dir := t.TempDir()
	logger, err := logging.New(logging.Config{Root: entiredir.OpenerAt(dir), Dir: logging.LogsName, Level: slog.LevelDebug})
	require.NoError(t, err)
	t.Cleanup(func() { _ = logger.Close() })
	return logging.WithLogger(context.Background(), logger), func() string {
		require.NoError(t, logger.Close())
		data, err := os.ReadFile(filepath.Join(dir, logging.LogsDir, logging.LogFileName))
		require.NoError(t, err)
		return string(data)
	}
}

// A failed fetch logs only what kind of failure it was: an error's text can
// carry the server's response, which may echo another session's row, or a
// value from the list quoted back.
func TestRunFetchSessionIntentOverlap_FailureLogCarriesNoServerText(t *testing.T) {
	const sentinel = "SENTINEL-other-persons-intent"
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    []string
	}{
		{name: "server error echoes a row", handler: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, `{"error":{"code":"boom","message":"%s"},"detail":"%s","request_id":"%s"}`, sentinel, sentinel, sentinel)
		}, want: []string{`"failure":"http_status"`, `"status":500`}},
		{name: "malformed last seen", handler: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"session_intents":[{"agent":"codex","session_id":"x","intent":"%s","last_seen_at":"%s"}]}`, sentinel, sentinel)
		}, want: []string{`"failure":"decode"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir, t.Setenv and the client seam.
			overlapFetchRepo(t)
			server := httptest.NewServer(tt.handler)
			t.Cleanup(server.Close)
			stubOverlapClient(t, clientFor(server))
			ctx, logs := overlapTestLogger(t)

			require.NoError(t, runFetchSessionIntentOverlap(ctx, overlapFetchSession, true))

			require.True(t, readOverlapCache(t).Failed)
			out := logs()
			require.Contains(t, out, "session intent overlap fetch failed")
			for _, want := range tt.want {
				require.Contains(t, out, want)
			}
			require.NotContains(t, out, sentinel)
		})
	}
}

func TestOverlapFetchFailure(t *testing.T) {
	t.Parallel()
	deadline, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(cancel)
	var v map[string]any
	syntaxErr := json.Unmarshal([]byte(`{"a":`), &v)
	var s string
	typeErr := json.Unmarshal([]byte(`1`), &s)
	_, parseErr := time.Parse(time.RFC3339, "not a time")
	tests := []struct {
		name       string
		err        error
		want       string
		wantStatus int
	}{
		{name: "not logged in", err: fmt.Errorf("open repo client: %w", auth.ErrNotLoggedIn), want: "not_logged_in"},
		{name: "not onboarded", err: fmt.Errorf("open repo client: %w", errRepoNotOnboarded), want: "not_onboarded"},
		{name: "no repository on Entire", err: fmt.Errorf("open repo client: %w: no origin remote", errSessionIntentNoRepo), want: "no_repo"},
		{name: "server without session intents", err: errSessionIntentsUnsupported, want: "unsupported_server"},
		{name: "insecure override", err: fmt.Errorf("base URL check: %w", api.ErrInsecureHTTP), want: "refused_insecure"},
		{name: "http status", err: fmt.Errorf("list session intents: %w", &api.HTTPError{StatusCode: 502, Message: "secret"}), want: "http_status", wantStatus: 502},
		{name: "timeout", err: fmt.Errorf("list: %w", deadline.Err()), want: "timeout"},
		{name: "canceled", err: fmt.Errorf("list: %w", context.Canceled), want: "canceled"},
		{name: "network", err: &url.Error{Op: "Get", URL: "https://x", Err: errors.New("connection refused")}, want: "network"},
		{name: "decode syntax", err: fmt.Errorf("decode JSON response: %w", syntaxErr), want: "decode"},
		{name: "decode type", err: fmt.Errorf("decode JSON response: %w", typeErr), want: "decode"},
		{name: "decode parse time", err: fmt.Errorf("decode JSON response: %w", parseErr), want: "decode"},
		{name: "other", err: errors.New("anything else"), want: "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			kind, status := overlapFetchFailure(tt.err)
			require.Equal(t, tt.want, kind)
			require.Equal(t, tt.wantStatus, status)
		})
	}
}

func TestRunFetchSessionIntentOverlap_InvalidSessionID(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and t.Setenv.
	overlapFetchRepo(t)
	require.Error(t, runFetchSessionIntentOverlap(context.Background(), "../escape", true))
}
