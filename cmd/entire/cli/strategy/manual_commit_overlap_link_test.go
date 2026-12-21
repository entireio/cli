package strategy

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// Two commits overlap: B is prepared once A has landed but before A's
// post-commit runs, and both stamp a trailer of their own for an idle
// session's pending work. A's post-commit condenses that work into X, so B's
// finds nothing left and its trailer Y is never written (#3120). B is then
// recorded on X, which keeps the one copy of the session's range.
func TestPostCommit_OverlappingCommitIsLinkedToTheCheckpointThatTookItsWork(t *testing.T) {
	ctx := context.Background()
	dir := setupGitRepo(t)
	t.Chdir(dir)
	s := NewManualCommitStrategy()
	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	setupSessionWithCheckpoint(t, s, repo, dir, "idle-session") // records test.txt
	state, err := s.loadSessionState(ctx, "idle-session")
	require.NoError(t, err)
	state.Phase = session.PhaseIdle
	old := time.Now().Add(-time.Hour)
	state.LastInteractionTime = &old
	require.NoError(t, s.saveSessionState(ctx, state))

	testutil.GitAdd(t, dir, "test.txt")
	first := prepareMessage(t, "first\n") // stamps X
	testutil.GitCommit(t, dir, first)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "test.txt"), []byte("agent modified content\nby hand\n"), 0o644))
	testutil.GitAdd(t, dir, "test.txt")
	second := prepareMessage(t, "second\n") // stamps Y, before A's post-commit

	require.NoError(t, NewManualCommitStrategy().PostCommit(ctx)) // A: condenses into X
	condensed, err := s.loadSessionState(ctx, "idle-session")
	require.NoError(t, err)
	require.Equal(t, state.Condensations+1, condensed.Condensations, "A's condensation is counted")
	testutil.GitCommit(t, dir, second)
	require.NoError(t, NewManualCommitStrategy().PostCommit(ctx)) // B: links itself to X

	r, err := gitrepo.OpenPath(dir)
	require.NoError(t, err)
	defer r.Close()
	head, err := r.Head()
	require.NoError(t, err)
	store, err := s.getPersistentStore(ctx, r)
	require.NoError(t, err)

	x := id.MustCheckpointID(checkpointIDs(first)[0])
	y := id.MustCheckpointID(checkpointIDs(second)[0])
	require.NotEqual(t, x, y)
	_, err = store.ReadSessionContent(ctx, y, 0)
	require.ErrorIs(t, err, checkpoint.ErrCheckpointNotFound, "the session's range is stored once, in X")
	summary, err := store.Read(ctx, x)
	require.NoError(t, err)
	require.NotNil(t, summary)
	require.Equal(t, []checkpoint.LinkedCommit{{SHA: head.Hash().String()}}, summary.LinkedCommits)
}

// A session links its commit only when it was condensed exactly once since
// prepare, into a checkpoint other than the commit's: that condensation took
// the stamped work. After two, the last checkpoint may hold only later work.
func TestOverlapLinks_NotesOnlyWorkAnotherCheckpointTookSincePrepare(t *testing.T) {
	t.Parallel()
	const (
		own      = id.CheckpointID("aaaaaaaaaaaa")
		earlier  = id.CheckpointID("bbbbbbbbbbbb")
		taken    = id.CheckpointID("cccccccccccc")
		takenToo = id.CheckpointID("dddddddddddd")
		later    = id.CheckpointID("eeeeeeeeeeee")
	)
	links := newOverlapLinks(own, stampedSessions{StampedWork: map[string]int{
		"condensed-here":    0,
		"never-condensed":   0,
		"unchanged":         1,
		"cleared":           1,
		"taken":             0,
		"taken-from-before": 1,
		"taken-twice":       0,
		"taken-elsewhere":   0,
		"taken-then-later":  0,
	}})
	for sessionID, after := range map[string]struct {
		condensations int
		last          id.CheckpointID
	}{
		"condensed-here":    {1, own},
		"never-condensed":   {0, ""},
		"unchanged":         {1, earlier},
		"cleared":           {2, ""},
		"taken":             {1, taken},
		"taken-from-before": {2, taken},
		"taken-twice":       {1, taken},
		"taken-elsewhere":   {1, takenToo},
		"taken-then-later":  {2, later},
		"not-stamped":       {1, later},
	} {
		links.note(&SessionState{SessionID: sessionID, Condensations: after.condensations, LastCheckpointID: after.last})
	}
	require.ElementsMatch(t, []id.CheckpointID{taken, takenToo}, links.takenBy)
}
