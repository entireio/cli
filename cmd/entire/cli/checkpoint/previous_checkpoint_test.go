package checkpoint

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/redact"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func previousPtr(cid id.CheckpointID) *id.CheckpointID { return &cid }

func writePreviousTestSession(t *testing.T, store *GitStore, cpID id.CheckpointID, sessionID string, previous *id.CheckpointID) {
	t.Helper()
	require.NoError(t, store.Write(context.Background(), Session{
		CheckpointID:         cpID,
		SessionID:            sessionID,
		Strategy:             "manual-commit",
		Transcript:           redact.AlreadyRedacted([]byte(`{"type":"user","message":"hi"}` + "\n")),
		FilesTouched:         []string{"a.go"},
		Agent:                agent.AgentTypeClaudeCode,
		AuthorName:           "Test",
		AuthorEmail:          "test@example.com",
		PreviousCheckpointID: previous,
	}))
}

// previous_checkpoint_id has three states on the wire: absent (not
// recorded), "" (the session's first checkpoint) and an ID.
func TestWrite_PreviousCheckpointIDStates(t *testing.T) {
	t.Parallel()
	repo := setupTestRepo(t)
	store := NewGitStore(repo, DefaultV1Refs())
	cpID := id.MustCheckpointID("a1b2c3d4e5f6")
	prev := id.MustCheckpointID("0a0b0c0d0e0f")

	writePreviousTestSession(t, store, cpID, "unknown", nil)
	writePreviousTestSession(t, store, cpID, "first", previousPtr(id.EmptyCheckpointID))
	writePreviousTestSession(t, store, cpID, "later", previousPtr(prev))

	unknown := readRawKeys(t, store, cpID.Path()+"/0/"+paths.MetadataFileName)
	assert.NotContains(t, unknown, "previous_checkpoint_id")
	first := readRawKeys(t, store, cpID.Path()+"/1/"+paths.MetadataFileName)
	assert.JSONEq(t, `""`, string(first["previous_checkpoint_id"]))
	later := readRawKeys(t, store, cpID.Path()+"/2/"+paths.MetadataFileName)
	assert.JSONEq(t, `"0a0b0c0d0e0f"`, string(later["previous_checkpoint_id"]))

	meta, err := store.ReadSessionMetadata(context.Background(), cpID, 1)
	require.NoError(t, err)
	require.NotNil(t, meta.PreviousCheckpointID, `"" must read back as recorded, not absent`)
	assert.True(t, meta.PreviousCheckpointID.IsEmpty())
}

// A rewrite of a session slot keeps the previous checkpoint already stored
// there (the list has grown since, so the rewrite's value would be wrong),
// and fills one in only where none was recorded.
func TestWrite_RewriteKeepsStoredPreviousCheckpointID(t *testing.T) {
	t.Parallel()
	repo := setupTestRepo(t)
	store := NewGitStore(repo, DefaultV1Refs())
	cpID := id.MustCheckpointID("b1b2c3d4e5f6")
	stored := id.MustCheckpointID("0a0b0c0d0e0f")
	later := id.MustCheckpointID("1a1b1c1d1e1f")

	writePreviousTestSession(t, store, cpID, "recorded", previousPtr(stored))
	writePreviousTestSession(t, store, cpID, "recorded", previousPtr(later))
	writePreviousTestSession(t, store, cpID, "recorded", nil)
	meta, err := store.ReadSessionMetadata(context.Background(), cpID, 0)
	require.NoError(t, err)
	require.NotNil(t, meta.PreviousCheckpointID)
	assert.Equal(t, stored, *meta.PreviousCheckpointID)

	writePreviousTestSession(t, store, cpID, "first", previousPtr(id.EmptyCheckpointID))
	writePreviousTestSession(t, store, cpID, "first", previousPtr(later))
	meta, err = store.ReadSessionMetadata(context.Background(), cpID, 1)
	require.NoError(t, err)
	require.NotNil(t, meta.PreviousCheckpointID)
	assert.True(t, meta.PreviousCheckpointID.IsEmpty(), "a recorded first checkpoint stays the first")

	writePreviousTestSession(t, store, cpID, "unrecorded", nil)
	writePreviousTestSession(t, store, cpID, "unrecorded", previousPtr(later))
	meta, err = store.ReadSessionMetadata(context.Background(), cpID, 2)
	require.NoError(t, err)
	require.NotNil(t, meta.PreviousCheckpointID)
	assert.Equal(t, later, *meta.PreviousCheckpointID)
}

func TestMetadataRoundTripKeepsPreviousCheckpointID(t *testing.T) {
	t.Parallel()
	for _, in := range []string{`""`, `"0a0b0c0d0e0f"`} {
		var m Metadata
		require.NoError(t, json.Unmarshal([]byte(`{"checkpoint_id":"a1b2c3d4e5f6","previous_checkpoint_id":`+in+`}`), &m))
		out, err := json.Marshal(m)
		require.NoError(t, err)
		var doc map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(out, &doc))
		assert.JSONEq(t, in, string(doc["previous_checkpoint_id"]))
	}
}
