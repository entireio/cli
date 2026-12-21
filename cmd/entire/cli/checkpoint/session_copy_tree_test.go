package checkpoint

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteSessionRef_CopyRewriteIsParentlessAndNamesItsWriter(t *testing.T) {
	t.Parallel()
	repo, _ := newBareStore(t)
	ctx := context.Background()
	ref, err := SessionRefName("claude-code", "sess-1", testLogID)
	require.NoError(t, err)
	c := content(lines(2, 0))
	c.ParentlessRewrite, c.Writer, c.FirstLine = true, "w1", 7
	_, err = WriteSessionRef(ctx, repo, ref, c)
	require.NoError(t, err)
	c.Transcript = content(lines(3, 0)).Transcript
	_, err = WriteSessionRef(ctx, repo, ref, c)
	require.NoError(t, err)
	appended := readStored(t, repo, ref)
	assert.Len(t, appended.commit.ParentHashes, 1, "an append keeps its parent")
	assert.Equal(t, 7, appended.meta.FirstLine)
	assert.Equal(t, "w1", SessionRefWriter(appended.commit.Message))

	c.Ruleset = "stricter rules"
	_, err = WriteSessionRef(ctx, repo, ref, c)
	require.NoError(t, err)
	rewritten := readStored(t, repo, ref)
	assert.Empty(t, rewritten.commit.ParentHashes, "a copy's rewrite leaves the less-redacted history unreachable")
	assert.Equal(t, 1, rewritten.meta.Revision)
}

func TestFindSessionRef_NeverMints(t *testing.T) {
	t.Parallel()
	repo, dir := newBareStore(t)
	ctx := context.Background()
	_, _, found, err := FindSessionRef(ctx, dir, "claude-code", "sess-1")
	require.NoError(t, err)
	assert.False(t, found)

	ref, err := SessionRefName("claude-code", "sess-1", testLogID)
	require.NoError(t, err)
	_, err = WriteSessionRef(ctx, repo, ref, content(lines(1, 0)))
	require.NoError(t, err)
	got, logID, found, err := FindSessionRef(ctx, dir, "claude-code", "sess-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, ref, got)
	assert.Equal(t, testLogID, logID)
}

func TestReadSessionRefTip_ConcatenatesChunks(t *testing.T) {
	t.Parallel()
	repo, _ := newBareStore(t)
	ctx := context.Background()
	ref, err := SessionRefName("claude-code", "sess-1", testLogID)
	require.NoError(t, err)
	_, ok, err := ReadSessionRefTip(repo, ref)
	require.NoError(t, err)
	assert.False(t, ok)

	_, err = WriteSessionRef(ctx, repo, ref, content(lines(2, 0)))
	require.NoError(t, err)
	_, err = WriteSessionRef(ctx, repo, ref, content(lines(5, 0)))
	require.NoError(t, err)
	snap, ok, err := ReadSessionRefTip(repo, ref)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, lines(5, 0), string(snap.Transcript))
	assert.Equal(t, "hello", snap.Prompt)
	assert.Equal(t, 5, snap.Meta.Lines)
	assert.Equal(t, testLogID, snap.Meta.LogID)
}

func TestSessionRefLinesBefore_TakesTheLastWriteBeforeTheLink(t *testing.T) {
	t.Parallel()
	repo, _ := newBareStore(t)
	ctx := context.Background()
	ref, err := SessionRefName("claude-code", "sess-1", testLogID)
	require.NoError(t, err)
	base := time.Date(2026, time.December, 20, 10, 0, 0, 0, time.UTC)
	n, err := SessionRefLinesBefore(repo, ref, base)
	require.NoError(t, err)
	assert.Zero(t, n, "no ref: the copy starts at the first line")

	for i, at := range []time.Time{base, base.Add(time.Minute), base.Add(2 * time.Minute)} {
		c := content(lines(3*(i+1), 0))
		c.Now = at
		_, err = WriteSessionRef(ctx, repo, ref, c)
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		link time.Time
		want int
	}{
		{base, 0},
		{base.Add(30 * time.Second), 3},
		{base.Add(90 * time.Second), 6},
		{base.Add(time.Hour), 9},
	} {
		n, err := SessionRefLinesBefore(repo, ref, tc.link)
		require.NoError(t, err)
		assert.Equal(t, tc.want, n, "link at %s", tc.link)
	}
}

func TestSessionRefPushQueue_IsSeparateFromCheckpoints(t *testing.T) {
	t.Parallel()
	repo, _ := newBareStore(t)
	ctx := context.Background()
	sessions, err := SessionRefPushQueueForRepo(ctx, repo)
	require.NoError(t, err)
	checkpoints, err := PushQueueForRepo(ctx, repo)
	require.NoError(t, err)
	require.NoError(t, sessions.EnqueueEntry(PushQueueEntry{Ref: plumbing.ReferenceName(SessionRefPrefix + "x")}))
	got, err := checkpoints.Peek()
	require.NoError(t, err)
	assert.Empty(t, got, "a session copy is never listed as a checkpoint")
	got, err = sessions.Peek()
	require.NoError(t, err)
	assert.Len(t, got, 1)
}

func TestSessionRefKeyHash(t *testing.T) {
	t.Parallel()
	key, err := SessionRefKey("claude-code", "sess-1")
	require.NoError(t, err)
	ref, err := SessionRefName("claude-code", "sess-1", "01KCZ8Y4ZQ3N5V9X2B7H6M4T1R")
	require.NoError(t, err)
	got, ok := SessionRefKeyHash(ref)
	require.True(t, ok)
	assert.Equal(t, SessionKeyHash(key), got)
	assert.True(t, strings.HasPrefix(ref.String(), SessionRefDirForHash(got)))
	_, ok = SessionRefKeyHash("refs/entire/sessions/ab/short/x")
	assert.False(t, ok)
}
