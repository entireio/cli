package checkpoint

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/redact"
)

const (
	writtenByFirst  = "1111111111111111111111111111111111111111"
	writtenBySecond = "2222222222222222222222222222222222222222"
)

type writtenByStore interface {
	Write(ctx context.Context, req WriteRequest) error
	Read(ctx context.Context, checkpointID id.CheckpointID) (*CheckpointSummary, error)
	List(ctx context.Context) ([]CheckpointInfo, error)
}

// forEachWrittenByBackend runs fn against both persistent git backends, since
// either could shadow the shared summary writer.
func forEachWrittenByBackend(t *testing.T, fn func(t *testing.T, store writtenByStore)) {
	t.Helper()
	for _, b := range []struct {
		name     string
		newStore func(repo *git.Repository) writtenByStore
	}{
		{"git-branch store", func(repo *git.Repository) writtenByStore { return NewGitStore(repo, DefaultV1Refs()) }},
		{"git-refs store", func(repo *git.Repository) writtenByStore { return newGitRefsStore(repo) }},
	} {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			repo, _ := setupBranchTestRepo(t)
			fn(t, b.newStore(repo))
		})
	}
}

func writeWrittenBySession(t *testing.T, store writtenByStore, cpID id.CheckpointID, sessionID string, writtenBy ...string) {
	t.Helper()
	require.NoError(t, store.Write(context.Background(), Session{
		CheckpointID:     cpID,
		SessionID:        sessionID,
		Strategy:         "manual-commit",
		Transcript:       redact.AlreadyRedacted([]byte(`{"type":"user","text":"` + sessionID + `"}` + "\n")),
		Prompts:          []string{"do the thing"},
		AuthorName:       "Test",
		AuthorEmail:      "test@test.com",
		WrittenByCommits: writtenBy,
	}))
}

func readWrittenBy(t *testing.T, store writtenByStore, cpID id.CheckpointID) []string {
	t.Helper()
	summary, err := store.Read(context.Background(), cpID)
	require.NoError(t, err)
	require.NotNil(t, summary)
	return summary.WrittenByCommits
}

// A commit's write records it; a later commit writing the same checkpoint (an
// amend keeping the trailer) is appended after it, and a write no commit made
// (a session attached later, a backfill-style rewrite) keeps both.
func TestWrite_WrittenByCommitsAppendsAndSurvivesRewrites(t *testing.T) {
	t.Parallel()
	forEachWrittenByBackend(t, func(t *testing.T, store writtenByStore) {
		cpID := id.MustCheckpointID("a1b2c3d4e5f6")

		writeWrittenBySession(t, store, cpID, "session-one", writtenByFirst)
		assert.Equal(t, []string{writtenByFirst}, readWrittenBy(t, store, cpID))

		writeWrittenBySession(t, store, cpID, "session-one", writtenBySecond)
		assert.Equal(t, []string{writtenByFirst, writtenBySecond}, readWrittenBy(t, store, cpID),
			"the amended commit is appended and the original commit stays recorded")

		writeWrittenBySession(t, store, cpID, "attached-later")
		assert.Equal(t, []string{writtenByFirst, writtenBySecond}, readWrittenBy(t, store, cpID),
			"a write no commit made keeps the recorded commits")

		// Several sessions condensed by one commit each pass the same SHA.
		writeWrittenBySession(t, store, cpID, "session-two", strings.ToUpper(writtenBySecond), "")
		assert.Equal(t, []string{writtenByFirst, writtenBySecond}, readWrittenBy(t, store, cpID),
			"a commit already recorded is not added again, whatever its case")
	})
}

// A checkpoint no commit wrote has no written_by_commits key at all.
func TestWrite_WrittenByCommitsOmittedWhenEmpty(t *testing.T) {
	t.Parallel()
	forEachWrittenByBackend(t, func(t *testing.T, store writtenByStore) {
		cpID := id.MustCheckpointID("a1b2c3d4e5f6")
		writeWrittenBySession(t, store, cpID, "session-one")

		summary, err := store.Read(context.Background(), cpID)
		require.NoError(t, err)
		raw, err := json.Marshal(summary)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "written_by_commits")
	})
}

// written_by_commits is a record, not a link: a checkpoint that lists a commit
// only there is never reported as linked to it, through the listing or through
// a stub's summary.
func TestWrittenByCommitsDoesNotLink(t *testing.T) {
	t.Parallel()
	forEachWrittenByBackend(t, func(t *testing.T, store writtenByStore) {
		ctx := context.Background()
		cpID := id.MustCheckpointID("a1b2c3d4e5f6")
		writeWrittenBySession(t, store, cpID, "session-one", writtenByFirst)

		infos, err := store.List(ctx)
		require.NoError(t, err)
		require.Len(t, infos, 1)
		assert.Empty(t, infos[0].LinkedCommits)
		assert.Empty(t, CheckpointsLinkedTo(infos, writtenByFirst))

		stub := []CheckpointInfo{{CheckpointID: cpID, ListedStub: true, CreatedAt: time.Now()}}
		assert.Empty(t, CheckpointsLinkedToWithStubs(ctx, store, stub, writtenByFirst, time.Now()),
			"a stub's summary is read for its links, and written_by_commits is not one")
	})
}
