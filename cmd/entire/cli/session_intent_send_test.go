package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/stretchr/testify/require"
)

// entire-api refuses an intent over 200 characters, counted as characters,
// and redaction can lengthen an intent the parser already capped.
func TestTrimSessionIntent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, in string
		want     int
	}{
		{"short", "ship it", 7},
		{"exactly the limit", strings.Repeat("a", 200), 200},
		{"ascii over", strings.Repeat("a", 260), 200},
		{"multibyte over", strings.Repeat("é", 260), 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := trimSessionIntent(tc.in)
			require.True(t, utf8.ValidString(got))
			require.Equal(t, tc.want, utf8.RuneCountInString(got))
			require.True(t, strings.HasPrefix(tc.in, got))
		})
	}
}

// A deadline or cancellation while resolving origin is retried on the next
// turn, not treated as an origin Entire can never post for.
func TestOpenSessionIntentRepoClient_CanceledIsNotNoRepo(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := openSessionIntentRepoClient(ctx, false)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, errSessionIntentNoRepo)
}

// A git command that cannot answer (here: not a repository) is not a missing
// origin, so it does not hold the intent back.
func TestOpenSessionIntentRepoClient_GitFailureIsNotNoRepo(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	t.Chdir(dir)

	_, _, err := openSessionIntentRepoClient(t.Context(), false)
	require.Error(t, err)
	require.NotErrorIs(t, err, errSessionIntentNoRepo)
}

// recordIntentSpawns replaces the sender spawn with a recorder of the session
// IDs it was started for.
func recordIntentSpawns(t *testing.T) *[]string {
	t.Helper()
	var spawned []string
	spawn := sessionIntentSpawn
	sessionIntentSpawn = func(_, sessionID string) { spawned = append(spawned, sessionID) }
	t.Cleanup(func() { sessionIntentSpawn = spawn })
	return &spawned
}

func saveEndedIntentSession(t *testing.T, sessionID string, si session.IntentState) {
	t.Helper()
	now := time.Now()
	ended := now.Add(-10 * time.Minute)
	require.NoError(t, strategy.SaveSessionState(context.Background(), &strategy.SessionState{
		SessionID:           sessionID,
		BaseCommit:          testBaseCommit,
		Phase:               session.PhaseEnded,
		StartedAt:           now.Add(-time.Hour),
		EndedAt:             &ended,
		LastInteractionTime: &ended,
		SessionIntent:       &si,
	}))
}

// runResendPass runs the session-start retry of unsent ends as the start of
// startingSessionID would.
func runResendPass(t *testing.T, startingSessionID string) {
	t.Helper()
	states, err := strategy.ListSessionStates(context.Background())
	require.NoError(t, err)
	resendOverdueSessionIntentEnds(context.Background(), states, startingSessionID)
}

// saveDueIntentEnd saves an ended session whose sent intent's end is overdue.
func saveDueIntentEnd(t *testing.T, sessionID string) {
	t.Helper()
	endedAt := time.Now().Add(-10 * time.Minute)
	oldSpawn := time.Now().Add(-time.Hour)
	saveEndedIntentSession(t, sessionID, session.IntentState{
		Text: "ship it", SetAt: endedAt, SentText: "ship it", SentSetAt: &endedAt,
		EndedAt: &endedAt, SpawnedAt: &oldSpawn,
	})
}

func loadIntentState(t *testing.T, sessionID string) *session.IntentState {
	t.Helper()
	st, err := strategy.LoadSessionState(context.Background(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, st)
	return st.SessionIntent
}

// No hook runs for an ended session again, so a later session's start sends
// any end still owed to entire-api: not one already sent, held back, or whose
// sender just started, and never the starting session's own. A retry runs in
// whichever worktree starts a session, never the session's own hook, so it
// sends no intent: an intent entire-api never had has no end to send.
func TestResendOverdueSessionIntentEnds(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and the spawn seam are process-global.
	t.Chdir(setupGitRepoForPhaseTest(t))
	writeSessionIntentSetting(t, true)
	spawned := recordIntentSpawns(t)

	now := time.Now()
	endedAt := now.Add(-10 * time.Minute)
	oldSpawn := now.Add(-time.Hour)
	recentSpawn := now.Add(-10 * time.Second)
	blockedUntil := now.Add(time.Hour)
	sentEnd := func() session.IntentState {
		return session.IntentState{
			Text: "ship it", SetAt: endedAt, SentText: "ship it", SentSetAt: &endedAt,
			EndedAt: &endedAt, SpawnedAt: &oldSpawn,
		}
	}

	due := sentEnd()
	saveEndedIntentSession(t, "2026-12-15-intent-end-due", due)
	alreadySent := sentEnd()
	alreadySent.EndedSent = true
	saveEndedIntentSession(t, "2026-12-15-intent-end-sent", alreadySent)
	blocked := sentEnd()
	blocked.BlockedUntil = &blockedUntil
	saveEndedIntentSession(t, "2026-12-15-intent-end-blocked", blocked)
	throttled := sentEnd()
	throttled.SpawnedAt = &recentSpawn
	saveEndedIntentSession(t, "2026-12-15-intent-end-throttled", throttled)
	saveEndedIntentSession(t, "2026-12-15-intent-end-starting", sentEnd())
	saveEndedIntentSession(t, "2026-12-15-intent-end-never-sent", session.IntentState{
		Text: "ship it", SetAt: endedAt, EndedAt: &endedAt, SpawnedAt: &oldSpawn,
	})

	before := time.Now()
	runResendPass(t, "2026-12-15-intent-end-starting")

	require.Equal(t, []string{"2026-12-15-intent-end-due"}, *spawned)
	got := loadIntentState(t, "2026-12-15-intent-end-due").SpawnedAt
	require.NotNil(t, got)
	require.False(t, got.Before(before), "the spawn is recorded, so the next start does not repeat it")
	require.True(t, loadIntentState(t, "2026-12-15-intent-end-throttled").SpawnedAt.Equal(recentSpawn),
		"a throttled session is left as it was")

	runResendPass(t, "2026-12-15-intent-end-starting")
	require.Len(t, *spawned, 1, "a sender just started for the end, so another start waits")
}

// Opted out, the end of an intent entire-api may hold still goes out, so it
// leaves the list; an intent that was never sent has no end to send.
func TestResendOverdueSessionIntentEnds_OptedOut(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and the spawn seam are process-global.
	t.Chdir(setupGitRepoForPhaseTest(t))
	writeSessionIntentSetting(t, false)
	spawned := recordIntentSpawns(t)

	endedAt := time.Now().Add(-10 * time.Minute)
	oldSpawn := time.Now().Add(-time.Hour)
	saveEndedIntentSession(t, "2026-12-15-intent-end-held", session.IntentState{
		Text: "ship it", SetAt: endedAt, SentText: "ship it", SentSetAt: &endedAt,
		EndedAt: &endedAt, SpawnedAt: &oldSpawn,
	})
	saveEndedIntentSession(t, "2026-12-15-intent-end-never-sent", session.IntentState{
		Text: "ship it", SetAt: endedAt, EndedAt: &endedAt, SpawnedAt: &oldSpawn,
	})

	runResendPass(t, "2026-12-15-intent-end-other")

	require.Equal(t, []string{"2026-12-15-intent-end-held"}, *spawned)
}

// One session start starts a few senders at most; a backlog of unsent ends is
// left to later starts.
func TestResendOverdueSessionIntentEnds_CapsSendersPerStart(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and the spawn seam are process-global.
	t.Chdir(setupGitRepoForPhaseTest(t))
	writeSessionIntentSetting(t, true)
	spawned := recordIntentSpawns(t)
	var due []string
	for i := range 7 {
		id := fmt.Sprintf("2026-12-15-intent-end-backlog-%d", i)
		saveDueIntentEnd(t, id)
		due = append(due, id)
	}

	runResendPass(t, "2026-12-15-intent-end-starting")
	require.Len(t, *spawned, 5, "one start starts at most five senders")

	runResendPass(t, "2026-12-15-intent-end-starting")
	require.ElementsMatch(t, due, *spawned, "the next start sends the rest, each once")
}

// A session whose state lock is held, as a condensation holds it for tens of
// seconds, must not stall the session-start hook: the retry skips it.
func TestResendOverdueSessionIntentEnds_SkipsALockedSession(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and the spawn seam are process-global.
	t.Chdir(setupGitRepoForPhaseTest(t))
	writeSessionIntentSetting(t, true)
	spawned := recordIntentSpawns(t)
	const locked, free = "2026-12-15-intent-end-locked", "2026-12-15-intent-end-free"
	saveDueIntentEnd(t, locked)
	saveDueIntentEnd(t, free)

	holding, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- strategy.MutateSessionState(context.Background(), locked, func(*strategy.SessionState) error {
			close(holding)
			<-release
			return strategy.ErrMutationSkip
		})
	}()
	<-holding
	states, err := strategy.ListSessionStates(context.Background())
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		resendOverdueSessionIntentEnds(context.Background(), states, "2026-12-15-intent-end-starting")
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		close(release)
		t.Fatal("the retry waited on a held state lock")
	}
	close(release)
	require.NoError(t, <-held)

	require.Equal(t, []string{free}, *spawned, "the locked session is skipped, the others are sent")
	require.Greater(t, time.Since(*loadIntentState(t, locked).SpawnedAt), 30*time.Minute,
		"the skipped session is left for a later start")
}

// A session's home is the worktree it recorded, compared after cleaning, and a
// state written before worktrees were recorded counts as home, as it does for
// every other agent hook.
func TestSessionIntentHome(t *testing.T) {
	t.Parallel()
	const root = "/repo/wt"
	for _, tc := range []struct {
		name     string
		recorded string
		want     bool
	}{
		{"empty recorded worktree counts as home", "", true},
		{"same worktree", root, true},
		{"trailing slash", root + "/", true},
		{"dot segment", "/repo/./wt", true},
		{"another worktree", "/repo/other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, sessionIntentHome(&strategy.SessionState{WorktreePath: tc.recorded}, root))
		})
	}
}

func saveActiveIntentSession(t *testing.T, sessionID, worktree string, si *session.IntentState) {
	t.Helper()
	require.NoError(t, strategy.SaveSessionState(context.Background(), &strategy.SessionState{
		SessionID: sessionID, BaseCommit: testBaseCommit, StartedAt: time.Now(), Phase: session.PhaseActive,
		WorktreePath: worktree, SessionIntent: si,
	}))
}

// An intent stated in another worktree than the session's home is not stored:
// the home holds the opt-out and privacy rules it would be sent under. A
// session with no recorded worktree is home.
func TestRecordSessionIntent_OnlyAtHome(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and the spawn seam are process-global.
	setupStopTestRepo(t)
	writeSessionIntentSetting(t, true)
	spawned := recordIntentSpawns(t)
	const foreign, legacy = "2026-12-15-intent-foreign", "2026-12-15-intent-legacy"
	saveActiveIntentSession(t, foreign, t.TempDir(), nil)
	saveActiveIntentSession(t, legacy, "", nil)

	recordSessionIntent(context.Background(), foreign, "ship it")
	recordSessionIntent(context.Background(), legacy, "ship it")

	require.Nil(t, loadIntentState(t, foreign), "another worktree stores no intent")
	require.Equal(t, "ship it", loadIntentState(t, legacy).Text, "empty recorded worktree counts as home")
	require.Equal(t, []string{legacy}, *spawned)
}

// Empty recorded worktree counts as home for sends: the sender may send its
// pending intent.
func TestLoadSessionIntentToSend_EmptyRecordedWorktreeCountsAsHome(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir is process-global.
	setupStopTestRepo(t)
	writeSessionIntentSetting(t, true)
	const id = "2026-12-15-intent-legacy-send"
	saveActiveIntentSession(t, id, "", &session.IntentState{Text: "ship it", SetAt: time.Now()})

	st, enabled, err := loadSessionIntentToSend(context.Background(), id)
	require.NoError(t, err)
	require.NotNil(t, st)
	require.True(t, enabled)
}

// A turn in another worktree starts no sender for a "still here", and does not
// revive an ended session's intent there; an end still owed goes out.
func TestMaybeSendSessionIntent_FromAnotherWorktree(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and the spawn seam are process-global.
	setupStopTestRepo(t)
	writeSessionIntentSetting(t, true)
	spawned := recordIntentSpawns(t)
	elsewhere := t.TempDir()
	sentAt := time.Now().Add(-time.Hour)
	const stillHere, ended = "2026-12-15-intent-foreign-still-here", "2026-12-15-intent-foreign-ended"
	saveActiveIntentSession(t, stillHere, elsewhere, &session.IntentState{
		Text: "ship it", SetAt: sentAt, SentText: "ship it", SentSetAt: &sentAt, SeenAt: &sentAt,
	})
	saveActiveIntentSession(t, ended, elsewhere, &session.IntentState{
		Text: "ship it", SetAt: sentAt, SentText: "ship it", SentSetAt: &sentAt, EndedAt: &sentAt,
	})

	maybeSendSessionIntent(context.Background(), stillHere, false)
	maybeSendSessionIntent(context.Background(), ended, true)

	require.Equal(t, []string{ended}, *spawned, "only the owed end starts a sender")
	require.NotNil(t, loadIntentState(t, ended).EndedAt, "the end is kept, not revived")
}
