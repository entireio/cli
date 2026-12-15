package strategy

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/trailers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// identityTestRepo initializes an isolated repo and chdirs into it.
func identityTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "f.txt", "init")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	t.Chdir(dir)
	return dir
}

// selfAncestorOwner returns the proclive.Identity of this test process's
// parent — a live process guaranteed to appear in the ancestry of any code
// this test calls in-process, standing in for the agent process that
// captureSessionOwner records as SessionState.Owner.
func selfAncestorOwner(t *testing.T) *proclive.Identity {
	t.Helper()
	id, ok := proclive.IdentityOf(os.Getppid())
	require.True(t, ok, "IdentityOf(parent) must resolve on supported platforms")
	return &id
}

func saveIdentitySession(t *testing.T, id string, mutate func(*SessionState)) {
	t.Helper()
	now := time.Now()
	state := &SessionState{
		SessionID:           id,
		BaseCommit:          "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		StartedAt:           now,
		LastInteractionTime: &now,
		Phase:               session.PhaseActive,
	}
	if mutate != nil {
		mutate(state)
	}
	require.NoError(t, SaveSessionState(context.Background(), state))
}

// mustListStates loads all session states for the states-accepting matchers.
func mustListStates(ctx context.Context, t *testing.T, s *ManualCommitStrategy) []*SessionState {
	t.Helper()
	states, err := s.listAllSessionStates(ctx)
	require.NoError(t, err)
	return states
}

// Regression: commit-to-session linking guessed by worktree path, so an agent
// committing in a sibling worktree lost linkage (or, with a poisoned state
// dir, linked to the wrong session — the sessC dangling-trailer incident).
// Identity matching attributes the commit to the session whose recorded agent
// process is an ancestor of the committing process, regardless of worktree.
//
// Not parallel: uses t.Chdir()
func TestFindSessionByCommitAncestry(t *testing.T) {
	ctx := context.Background()

	t.Run("matches the session whose agent is in the commit ancestry", func(t *testing.T) {
		identityTestRepo(t)
		anc := selfAncestorOwner(t)
		saveIdentitySession(t, "sess-agent", func(st *SessionState) {
			st.Owner = anc
			st.WorktreePath = "/somewhere/else/entirely"
		})

		s := NewManualCommitStrategy()
		got := s.findSessionByCommitAncestry(ctx, mustListStates(ctx, t, s))
		require.NotNil(t, got)
		assert.Equal(t, "sess-agent", got.SessionID, "identity match must ignore worktree paths")
	})

	t.Run("no recorded ancestry matches nothing", func(t *testing.T) {
		dir := identityTestRepo(t)
		saveIdentitySession(t, "sess-plain", func(st *SessionState) {
			st.Owner = nil
			st.WorktreePath = dir
		})

		s := NewManualCommitStrategy()
		assert.Nil(t, s.findSessionByCommitAncestry(ctx, mustListStates(ctx, t, s)))
	})

	t.Run("dead process refs cannot match a recycled PID", func(t *testing.T) {
		dir := identityTestRepo(t)
		saveIdentitySession(t, "sess-stale", func(st *SessionState) {
			// Same PID as a live ancestor, wrong start fingerprint: a
			// recycled PID.
			owner := *selfAncestorOwner(t)
			owner.Start += "-recycled"
			st.Owner = &owner
			st.WorktreePath = dir
		})

		s := NewManualCommitStrategy()
		assert.Nil(t, s.findSessionByCommitAncestry(ctx, mustListStates(ctx, t, s)))
	})

	t.Run("imported sessions never match", func(t *testing.T) {
		dir := identityTestRepo(t)
		anc := selfAncestorOwner(t)
		saveIdentitySession(t, "sess-imported", func(st *SessionState) {
			st.Owner = anc
			st.Kind = session.KindImported
			st.WorktreePath = dir
		})

		s := NewManualCommitStrategy()
		assert.Nil(t, s.findSessionByCommitAncestry(ctx, mustListStates(ctx, t, s)))
	})

	t.Run("sessions without a worktree never match", func(t *testing.T) {
		identityTestRepo(t)
		anc := selfAncestorOwner(t)
		saveIdentitySession(t, "sess-unplaced", func(st *SessionState) {
			st.Owner = anc
			st.WorktreePath = ""
		})

		s := NewManualCommitStrategy()
		assert.Nil(t, s.findSessionByCommitAncestry(ctx, mustListStates(ctx, t, s)))
	})

	t.Run("nested agent beats outer agent: nearest ancestor wins over recency", func(t *testing.T) {
		// Two real ancestors at different depths stand in for a nested agent
		// (nearer the commit) and the outer agent that spawned it. Depth must
		// decide the winner; interaction recency is only a tiebreak within one
		// depth — so the nearer, less recently interacting session wins.
		dir := identityTestRepo(t)
		ancestry, ok := proclive.CurrentAncestry()
		require.True(t, ok)
		chain := ancestry.Chain()
		if len(chain) < 2 {
			t.Skip("test process has fewer than two introspectable ancestors")
		}
		nested, outer := chain[0], chain[1]
		old := time.Now().Add(-2 * time.Hour)
		saveIdentitySession(t, "sess-nested", func(st *SessionState) {
			st.Owner = &nested
			st.LastInteractionTime = &old
			st.WorktreePath = dir
		})
		saveIdentitySession(t, "sess-outer", func(st *SessionState) {
			st.Owner = &outer
			st.WorktreePath = dir
		})

		s := NewManualCommitStrategy()
		got := s.findSessionByCommitAncestry(ctx, mustListStates(ctx, t, s))
		require.NotNil(t, got)
		assert.Equal(t, "sess-nested", got.SessionID,
			"the session whose agent is closest to the commit is its author, regardless of which interacted last")
	})

	t.Run("same agent recorded by two sessions: latest interaction wins", func(t *testing.T) {
		// A resumed agent process produces a new session ID with the same
		// ancestry; the commit belongs to the one currently interacting.
		dir := identityTestRepo(t)
		anc := selfAncestorOwner(t)
		old := time.Now().Add(-2 * time.Hour)
		saveIdentitySession(t, "sess-old", func(st *SessionState) {
			st.Owner = anc
			st.LastInteractionTime = &old
			st.WorktreePath = dir
		})
		saveIdentitySession(t, "sess-new", func(st *SessionState) {
			st.Owner = anc
			st.WorktreePath = dir
		})

		s := NewManualCommitStrategy()
		got := s.findSessionByCommitAncestry(ctx, mustListStates(ctx, t, s))
		require.NotNil(t, got)
		assert.Equal(t, "sess-new", got.SessionID)
	})
}

// Not parallel: uses t.Chdir()
func TestFindSessionsForCommitLinking_IdentityAddsGuestSession(t *testing.T) {
	ctx := context.Background()
	dir := identityTestRepo(t)

	// The exact-worktree session path matching finds (its pending content is
	// part of this worktree's commit and must stay in the set)...
	saveIdentitySession(t, "sess-here", func(st *SessionState) {
		st.WorktreePath = dir
	})
	// ...and the agent session bound elsewhere whose process made the commit
	// — invisible to path matching (exact matches exist, so the sibling
	// fallback never fires), which is exactly how sibling-worktree agent
	// commits lost their linkage.
	anc := selfAncestorOwner(t)
	saveIdentitySession(t, "sess-agent-elsewhere", func(st *SessionState) {
		st.Owner = anc
		st.WorktreePath = "/somewhere/else/entirely"
	})

	s := NewManualCommitStrategy()
	got, err := s.findSessionsForCommitLinking(ctx, dir)
	require.NoError(t, err)
	require.Len(t, got, 2, "worktree set plus the identity-matched guest")
	ids := []string{got[0].SessionID, got[1].SessionID}
	assert.Contains(t, ids, "sess-here")
	assert.Contains(t, ids, "sess-agent-elsewhere")
}

// addSiblingWorktree creates a real git worktree of dir so fallback matching
// (which verifies a shared git common dir) can see sessions recorded there.
func addSiblingWorktree(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(filepath.Dir(dir), filepath.Base(dir)+"-"+name)
	cmd := exec.CommandContext(context.Background(), "git", "-C", dir, "worktree", "add", "-b", name, path)
	cmd.Env = testutil.GitIsolatedEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	return path
}

// Regression: leaked imported fixture states (sessC) were eligible for
// commit linking and hijacked a commit's trailer. Imported sessions are
// historical records — a fresh commit must never link to one.
//
// Not parallel: uses t.Chdir()
func TestFindSessionsForWorktree_ImportedSessionsNeverLink(t *testing.T) {
	dir := identityTestRepo(t)
	saveIdentitySession(t, "sess-imported-here", func(st *SessionState) {
		st.WorktreePath = dir
		st.Kind = session.KindImported
	})

	s := NewManualCommitStrategy()
	got, err := s.findSessionsForWorktree(context.Background(), dir)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// Regression: a commit in a worktree with no sessions of its own, while
// candidate sessions existed in several other worktrees, declined to link
// even when only ONE of those sessions had interacted recently — the
// days-idle stragglers vetoed the obviously-live one. Liveness filters the
// ambiguity; two genuinely live worktrees still decline (never guess), now
// with a stderr hint instead of only a log line.
//
// Not parallel: uses t.Chdir()
func TestFindSessionsForWorktree_AmbiguityResolvedByLiveness(t *testing.T) {
	ctx := context.Background()

	t.Run("single live worktree wins over stale ones", func(t *testing.T) {
		dir := identityTestRepo(t)
		wtStale := addSiblingWorktree(t, dir, "stale")
		wtLive := addSiblingWorktree(t, dir, "live")
		stale := time.Now().Add(-48 * time.Hour)
		saveIdentitySession(t, "sess-stale", func(st *SessionState) {
			st.WorktreePath = wtStale
			st.LastInteractionTime = &stale
		})
		saveIdentitySession(t, "sess-live", func(st *SessionState) {
			st.WorktreePath = wtLive
		})

		s := NewManualCommitStrategy()
		got, err := s.findSessionsForWorktree(ctx, dir)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "sess-live", got[0].SessionID)
	})

	t.Run("an ended session kept only for its tokens does not veto a live one", func(t *testing.T) {
		// Headless automation in one worktree ended a no-change turn: its state
		// is kept for the tokens, but it has nothing a commit could carry.
		dir := identityTestRepo(t)
		wtEnded := addSiblingWorktree(t, dir, "ended")
		wtLive := addSiblingWorktree(t, dir, "live")
		saveIdentitySession(t, "sess-ended-headless", func(st *SessionState) {
			st.WorktreePath = wtEnded
			st.Phase = session.PhaseEnded
			st.CheckpointTokenUsage = &agent.TokenUsage{InputTokens: 20, APICallCount: 1}
		})
		saveIdentitySession(t, "sess-live", func(st *SessionState) {
			st.WorktreePath = wtLive
		})

		s := NewManualCommitStrategy()
		got, err := s.findSessionsForWorktree(ctx, dir)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "sess-live", got[0].SessionID)
	})

	t.Run("all candidates stale still declines", func(t *testing.T) {
		// The liveness filter must not turn "everything is days idle" into a
		// guess: with no recently-interacting session, spanning worktrees
		// stays ambiguous.
		dir := identityTestRepo(t)
		wtA := addSiblingWorktree(t, dir, "stale-a")
		wtB := addSiblingWorktree(t, dir, "stale-b")
		stale := time.Now().Add(-48 * time.Hour)
		saveIdentitySession(t, "sess-stale-a", func(st *SessionState) {
			st.WorktreePath = wtA
			st.LastInteractionTime = &stale
		})
		saveIdentitySession(t, "sess-stale-b", func(st *SessionState) {
			st.WorktreePath = wtB
			st.LastInteractionTime = &stale
		})

		s := NewManualCommitStrategy()
		got, err := s.findSessionsForWorktree(ctx, dir)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("two live worktrees decline, audibly — but only from the commit-linking path", func(t *testing.T) {
		dir := identityTestRepo(t)
		wtA := addSiblingWorktree(t, dir, "live-a")
		wtB := addSiblingWorktree(t, dir, "live-b")
		saveIdentitySession(t, "sess-live-a", func(st *SessionState) { st.WorktreePath = wtA })
		saveIdentitySession(t, "sess-live-b", func(st *SessionState) { st.WorktreePath = wtB })
		buf := captureStderrWriter(t)

		s := NewManualCommitStrategy()
		// The plain worktree matcher (amend/post-rewrite callers) declines
		// silently: an adopt hint on a history edit is noise.
		got, err := s.findSessionsForWorktree(ctx, dir)
		require.NoError(t, err)
		assert.Empty(t, got, "two live sessions in different worktrees is a genuine ambiguity — never guess")
		assert.Empty(t, buf.String(), "amend/post-rewrite paths must not print the adopt hint")

		// The commit-linking path announces the decline with the remedy —
		// only because identity matching could not rescue the commit either.
		got, err = s.findSessionsForCommitLinking(ctx, dir)
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.Contains(t, buf.String(), "session adopt", "an unlinked commit must say so on stderr, not hide in a log file")
	})

	t.Run("identity rescue suppresses the decline hint", func(t *testing.T) {
		// Regression (review finding on PR #2013): the hint used to print
		// from inside the worktree matcher, BEFORE the identity union ran —
		// so the PR's headline scenario (agent commit in a sibling worktree
		// rescued by identity) printed a false "none was linked" on a commit
		// that got a trailer moments later.
		dir := identityTestRepo(t)
		wtA := addSiblingWorktree(t, dir, "live-c")
		wtB := addSiblingWorktree(t, dir, "live-d")
		anc := selfAncestorOwner(t)
		saveIdentitySession(t, "sess-live-c", func(st *SessionState) {
			st.WorktreePath = wtA
			st.Owner = anc
		})
		saveIdentitySession(t, "sess-live-d", func(st *SessionState) { st.WorktreePath = wtB })
		buf := captureStderrWriter(t)

		s := NewManualCommitStrategy()
		got, err := s.findSessionsForCommitLinking(ctx, dir)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "sess-live-c", got[0].SessionID, "identity must rescue the ambiguous commit")
		assert.Empty(t, buf.String(), "a rescued commit must not tell the user nothing was linked")
	})

	t.Run("git sequence operation suppresses the decline hint", func(t *testing.T) {
		dir := identityTestRepo(t)
		wtA := addSiblingWorktree(t, dir, "rebase-a")
		wtB := addSiblingWorktree(t, dir, "rebase-b")
		saveIdentitySession(t, "sess-rebase-a", func(st *SessionState) { st.WorktreePath = wtA })
		saveIdentitySession(t, "sess-rebase-b", func(st *SessionState) { st.WorktreePath = wtB })
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git", "rebase-merge"), 0o755))
		buf := captureStderrWriter(t)

		s := NewManualCommitStrategy()
		got, err := s.findSessionsForCommitLinking(ctx, dir)
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.Empty(t, buf.String(), "replayed commits must not suggest adopting a session")
	})
}

func TestIsSessionHomeWorktree_CleansPaths(t *testing.T) {
	t.Parallel()

	statePath := filepath.Join("some", "repo")
	state := &SessionState{WorktreePath: statePath}
	worktreePath := statePath + string(os.PathSeparator) + "."

	assert.True(t, isSessionHomeWorktree(worktreePath, state))
}

func TestIsSessionHomeWorktree_RejectsUnknownPaths(t *testing.T) {
	t.Parallel()

	t.Run("commit worktree", func(t *testing.T) {
		t.Parallel()
		assert.False(t, isSessionHomeWorktree("", &SessionState{WorktreePath: "/session/home"}))
	})

	t.Run("session worktree", func(t *testing.T) {
		t.Parallel()
		assert.False(t, isSessionHomeWorktree("/commit/worktree", &SessionState{}))
	})
}

// Guest-linked sessions (identity-matched from a worktree other than their
// home) must never have worktree-coupled state advanced by the foreign
// commit: BaseCommit tracks the home worktree's HEAD, and rewriting it from
// another worktree breaks the session's next home commit.
// The inverse matters just as much — a session committed in its OWN worktree
// must keep advancing, or BaseCommit tracking silently freezes for everyone.
//
// Not parallel: uses t.Chdir()
func TestUpdateBaseCommitIfChanged_GuestWorktreeGating(t *testing.T) {
	ctx := context.Background()
	dir := identityTestRepo(t)
	s := NewManualCommitStrategy()

	home := &SessionState{
		SessionID:    "sess-home-gate",
		BaseCommit:   "1111111111111111111111111111111111111111",
		WorktreePath: dir,
		Phase:        session.PhaseActive,
	}
	s.updateBaseCommitIfChanged(ctx, home, "2222222222222222222222222222222222222222", dir)
	assert.Equal(t, "2222222222222222222222222222222222222222", home.BaseCommit,
		"a session in its home worktree must keep advancing BaseCommit")

	guest := &SessionState{
		SessionID:    "sess-guest-gate",
		BaseCommit:   "1111111111111111111111111111111111111111",
		WorktreePath: "/somewhere/else/entirely",
		Phase:        session.PhaseActive,
	}
	s.updateBaseCommitIfChanged(ctx, guest, "2222222222222222222222222222222222222222", dir)
	assert.Equal(t, "1111111111111111111111111111111111111111", guest.BaseCommit,
		"a guest-linked session's BaseCommit tracks its home worktree, not this commit")
}

// A guest condensation may advance transcript bookkeeping, but it must not
// consume the home worktree's pending state. The home worktree still holds
// uncommitted files that must survive until a home commit.
//
// Not parallel: uses t.Chdir().
func TestPostCommit_GuestCondensationPreservesHomePendingState(t *testing.T) {
	ctx := context.Background()
	homeDir := setupGitRepo(t)
	t.Chdir(homeDir)

	homeRepo, err := gitrepo.OpenPath(homeDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = homeRepo.Close() })

	s := NewManualCommitStrategy()
	sessionID := "sess-guest-pending"
	setupSessionWithCheckpoint(t, s, homeRepo, homeDir, sessionID)

	state, err := s.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	state.Owner = selfAncestorOwner(t)
	state.WorktreePath = homeDir
	state.Phase = session.PhaseActive
	require.NoError(t, s.saveSessionState(ctx, state))

	baseCommitBefore := state.BaseCommit
	stepCountBefore := state.StepCount
	filesTouchedBefore := append([]string(nil), state.FilesTouched...)
	hashesBefore := maps.Clone(state.TouchedFileHashes)
	require.NotEmpty(t, hashesBefore, "sanity: the home turn-end step recorded hashes")

	guestDir := addSiblingWorktree(t, homeDir, "guest-condense")
	t.Chdir(guestDir)
	testutil.WriteFile(t, guestDir, "guest.txt", "guest worktree content")
	testutil.GitAdd(t, guestDir, "guest.txt")
	recordStampedTrailer(context.Background(), id.MustCheckpointID("a1b2c3d4e5f6"))
	testutil.GitCommit(t, guestDir, "guest commit\n\n"+trailers.CheckpointTrailerKey+": a1b2c3d4e5f6\n")

	guestStrategy := NewManualCommitStrategy()
	require.NoError(t, guestStrategy.PostCommit(ctx))

	state, err = guestStrategy.loadSessionState(ctx, sessionID)
	require.NoError(t, err)
	assert.Equal(t, baseCommitBefore, state.BaseCommit, "guest commit must not advance the home worktree base")
	assert.Equal(t, stepCountBefore, state.StepCount, "guest condensation must keep the home session pending")
	assert.Equal(t, filesTouchedBefore, state.FilesTouched, "guest condensation must preserve home pending files")
	assert.Equal(t, hashesBefore, state.TouchedFileHashes, "guest condensation must preserve the home worktree's recorded hashes")
}

// Not parallel: uses t.Chdir()
func TestFindSessionsForCommitLinking_FallsBackToWorktree(t *testing.T) {
	ctx := context.Background()
	dir := identityTestRepo(t)

	saveIdentitySession(t, "sess-here-fallback", func(st *SessionState) {
		st.WorktreePath = dir
	})

	s := NewManualCommitStrategy()
	got, err := s.findSessionsForCommitLinking(ctx, dir)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "sess-here-fallback", got[0].SessionID,
		"human commits (no agent ancestry) keep worktree matching")
}

// isNearerOwner is the shared comparator behind commit attribution and caller
// resolution, and its contract covers input pairs neither caller produces
// today. Pinned directly so it stays true for a future one.
func TestIsNearerOwner_Contract(t *testing.T) {
	older := time.Now().Add(-time.Hour)
	newer := time.Now()
	stale := &SessionState{SessionID: "stale", LastInteractionTime: &older}
	fresh := &SessionState{SessionID: "fresh", LastInteractionTime: &newer}

	cases := []struct {
		name             string
		depth, bestDepth int
		state, best      *SessionState
		want             bool
	}{
		{"placed beats unplaced", 3, -1, stale, fresh, true},
		{"unplaced loses to placed", -1, 3, fresh, stale, false},
		{"nearer wins", 0, 1, stale, fresh, true},
		{"farther loses", 2, 1, fresh, stale, false},
		{"equal depth breaks by recency", 1, 1, fresh, stale, true},
		{"equal depth keeps the fresher incumbent", 1, 1, stale, fresh, false},
		{"both unplaced break by recency", -1, -1, fresh, stale, true},
		{"both unplaced keep the fresher incumbent", -1, -1, stale, fresh, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isNearerOwner(c.depth, c.bestDepth, c.state, c.best); got != c.want {
				t.Errorf("isNearerOwner(%d, %d, %s, %s) = %v, want %v",
					c.depth, c.bestDepth, c.state.SessionID, c.best.SessionID, got, c.want)
			}
		})
	}
}

// ENT-2463 through the commit hooks: the committer, started in the main
// checkout, commits from a sibling worktree where no session is homed, while
// another main-checkout session is mid-turn with pending work. Only the
// committer is stamped and condensed; the other session keeps its pending
// work for its own commit.
//
// Not parallel: uses t.Chdir().
func TestCommitHooks_IdentifiedCommitterLeavesMainCheckoutSessionsPending(t *testing.T) {
	ctx := context.Background()
	homeDir, err := filepath.EvalSymlinks(setupGitRepo(t))
	require.NoError(t, err, "the recorded home must match git's worktree list")
	t.Chdir(homeDir)
	homeRepo, err := gitrepo.OpenPath(homeDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = homeRepo.Close() })

	s := NewManualCommitStrategy()
	setupSessionWithCheckpoint(t, s, homeRepo, homeDir, "sess-unrelated")
	unrelated, err := s.loadSessionState(ctx, "sess-unrelated")
	require.NoError(t, err)
	unrelated.WorktreePath = homeDir
	unrelated.Phase = session.PhaseActive
	require.NoError(t, s.saveSessionState(ctx, unrelated))
	stepsBefore := unrelated.StepCount
	require.Positive(t, stepsBefore, "sanity: the unrelated session has pending work")

	setupSessionWithCheckpointAndFile(t, s, homeDir, "sess-committer", "notes.txt")
	committer, err := s.loadSessionState(ctx, "sess-committer")
	require.NoError(t, err)
	committer.Owner = selfAncestorOwner(t)
	committer.WorktreePath = homeDir
	committer.Phase = session.PhaseActive
	require.NoError(t, s.saveSessionState(ctx, committer))

	guestDir := addSiblingWorktree(t, homeDir, "committer-wt")
	t.Chdir(guestDir)
	testutil.WriteFile(t, guestDir, "guest.txt", "committer's shell edit")
	testutil.GitAdd(t, guestDir, "guest.txt")
	msg := prepareMessage(t, "committer's change\n")
	cps := checkpointIDs(msg)
	require.Len(t, cps, 1, "the committer's commit is stamped: %q", msg)
	testutil.GitCommit(t, guestDir, msg)
	require.NoError(t, NewManualCommitStrategy().PostCommit(ctx))

	unrelated, err = s.loadSessionState(ctx, "sess-unrelated")
	require.NoError(t, err)
	assert.Equal(t, stepsBefore, unrelated.StepCount, "the main checkout's mid-turn session keeps its pending work")
	assert.NotEqual(t, cps[0], unrelated.LastCheckpointID.String(), "the main checkout's session is not condensed into the commit")
	committer, err = s.loadSessionState(ctx, "sess-committer")
	require.NoError(t, err)
	assert.Equal(t, cps[0], committer.LastCheckpointID.String(), "the stamped checkpoint is the committer's")
}

// A commit hook walks its process ancestry once, however many identity
// decisions read it; outside a hook every read walks.
func TestCommitAncestry_OneWalkPerHook(t *testing.T) { //nolint:paralleltest // swaps currentAncestry
	walks := 0
	old := currentAncestry
	t.Cleanup(func() { currentAncestry = old })
	currentAncestry = func() (proclive.Ancestry, bool) {
		walks++
		return proclive.Ancestry{}, true
	}

	ctx := withCommitAncestry(context.Background())
	ctx = withCommitAncestry(ctx) // nested hook entry keeps the snapshot
	commitAncestry(ctx)
	commitAncestry(ctx)
	newCommitProvenance(ctx, nil)
	if walks != 1 {
		t.Fatalf("walks in one hook = %d, want 1", walks)
	}

	commitAncestry(context.Background())
	commitAncestry(context.Background())
	if walks != 3 {
		t.Fatalf("walks without a hook snapshot = %d, want 3", walks)
	}
}

func TestClaimIsLive(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		state *SessionState
		want  bool
	}{
		{"no owner, idle", &SessionState{Phase: session.PhaseIdle}, false},
	}
	// Only a platform that cannot introspect processes credits an active
	// session without a live owner; elsewhere an unrecorded owner or unknown
	// liveness earns nothing.
	unsupported := !proclive.Supported()
	cases = append(cases, []struct {
		name  string
		state *SessionState
		want  bool
	}{
		{"no owner, active", &SessionState{Phase: session.PhaseActive}, unsupported},
		{"unknown liveness, active", &SessionState{Phase: session.PhaseActive, Owner: &proclive.Identity{}}, unsupported},
	}...)
	if self, ok := proclive.IdentityOf(os.Getpid()); ok {
		cases = append(cases, struct {
			name  string
			state *SessionState
			want  bool
		}{"live owner, idle", &SessionState{Phase: session.PhaseIdle, Owner: &self}, true})
		dead := self
		dead.Start = "reused"
		cases = append(cases, struct {
			name  string
			state *SessionState
			want  bool
		}{"dead owner, active", &SessionState{Phase: session.PhaseActive, Owner: &dead}, false})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := claimIsLive(c.state); got != c.want {
				t.Errorf("claimIsLive = %v, want %v", got, c.want)
			}
		})
	}
}
