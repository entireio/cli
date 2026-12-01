package checkpoint

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/redact"
)

// Writers on a checkpoint whose session folders have gaps (0, 2, 3) must find
// each session through sessions[], and append a new session to a folder that
// does not exist yet, never into an existing one.

func gappedSessionWrite(cid id.CheckpointID, sessionID, prompt string) Session {
	return Session{
		CheckpointID:     cid,
		SessionID:        sessionID,
		Strategy:         "manual-commit",
		Transcript:       redact.AlreadyRedacted([]byte(`{"session":"` + sessionID + `","prompt":"` + prompt + `"}` + "\n")),
		Prompts:          []string{prompt},
		FilesTouched:     []string{sessionID + ".go"},
		CheckpointsCount: 1,
		AuthorName:       "Test Author",
		AuthorEmail:      "test@example.com",
	}
}

// requireSessions checks the checkpoint lists want in order, each read through
// both lookups.
func requireSessions(t *testing.T, store gappedStore, cid id.CheckpointID, want []string) {
	t.Helper()
	ctx := context.Background()
	summary, err := store.Read(ctx, cid)
	require.NoError(t, err)
	require.Len(t, summary.Sessions, len(want))
	results, err := store.ReadSessionsMetadata(ctx, cid)
	require.NoError(t, err)
	for i, sessionID := range want {
		require.NoError(t, results[i].Err, "session %d", i)
		assert.Equal(t, sessionID, results[i].Metadata.SessionID, "session %d", i)
	}
}

func TestGappedSessionFolders_AppendGoesToANewFolder(t *testing.T) {
	t.Parallel()
	for _, fx := range gappedFixtures() {
		t.Run(fx.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cid := id.MustCheckpointID("ec38b74f08e3")
			store := fx.build(t, cid, nil)

			require.NoError(t, store.Write(ctx, gappedSessionWrite(cid, "sess-4", "prompt of sess-4")))

			requireSessions(t, store, cid, []string{"sess-0", "sess-2", "sess-3", "sess-4"})
			summary, err := store.Read(ctx, cid)
			require.NoError(t, err)
			assert.Contains(t, summary.Sessions[3].Metadata, "/4/", "the new session takes the folder after the highest one")
			assert.Equal(t, 4, summary.CheckpointsCount, "aggregates count every listed session")
			assert.ElementsMatch(t, []string{"sess-0.go", "sess-2.go", "sess-3.go", "sess-4.go"}, summary.FilesTouched)

			content, err := store.ReadSessionContent(ctx, cid, 2)
			require.NoError(t, err)
			assert.Contains(t, string(content.Transcript), "sess-3", "folder 3 still holds sess-3")
		})
	}
}

func TestGappedSessionFolders_RewriteKeepsTheSessionsFolder(t *testing.T) {
	t.Parallel()
	for _, fx := range gappedFixtures() {
		t.Run(fx.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cid := id.MustCheckpointID("ec38b74f08e3")
			store := fx.build(t, cid, nil)

			require.NoError(t, store.Write(ctx, gappedSessionWrite(cid, "sess-3", "rewritten")))

			requireSessions(t, store, cid, wantAfterGap)
			prompts, err := store.ReadSessionPrompts(ctx, cid, 2)
			require.NoError(t, err)
			assert.Contains(t, prompts, "rewritten")
			prompts, err = store.ReadSessionPrompts(ctx, cid, 1)
			require.NoError(t, err)
			assert.Contains(t, prompts, "prompt of sess-2", "sess-2 is untouched")
		})
	}
}

func TestGappedSessionFolders_SummaryBackfillGoesToTheLatestSession(t *testing.T) {
	t.Parallel()
	for _, fx := range gappedFixtures() {
		t.Run(fx.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cid := id.MustCheckpointID("ec38b74f08e3")
			store := fx.build(t, cid, nil)

			require.NoError(t, store.Write(ctx, SessionSummary{CheckpointID: cid, Summary: &Summary{Intent: "summary of the latest"}}))

			latest, err := store.ReadSessionMetadata(ctx, cid, 2)
			require.NoError(t, err)
			require.NotNil(t, latest.Summary, "sess-3 is the latest session")
			assert.Equal(t, "summary of the latest", latest.Summary.Intent)
			middle, err := store.ReadSessionMetadata(ctx, cid, 1)
			require.NoError(t, err)
			assert.Nil(t, middle.Summary, "sess-2 must not receive the summary")
		})
	}
}

func TestGappedSessionFolders_TranscriptBackfillFindsTheSession(t *testing.T) {
	t.Parallel()
	for _, sessionIndex := range []int{1, 2} {
		sessionID := wantAfterGap[sessionIndex]
		for _, fx := range gappedFixtures() {
			t.Run(fx.name+"/"+sessionID, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				cid := id.MustCheckpointID("ec38b74f08e3")
				store := fx.build(t, cid, nil)

				require.NoError(t, store.Write(ctx, SessionTranscript{
					CheckpointID: cid,
					SessionID:    sessionID,
					Transcript:   redact.AlreadyRedacted([]byte(`{"finalized":"` + sessionID + `"}` + "\n")),
					Prompts:      []string{"finalized prompt"},
				}))

				for i, want := range wantAfterGap {
					content, err := store.ReadSessionContent(ctx, cid, i)
					require.NoError(t, err, "session %d", i)
					assert.Equal(t, want, content.Metadata.SessionID, "session %d", i)
					if i == sessionIndex {
						assert.Contains(t, string(content.Transcript), `"finalized"`, "session %d is the finalized one", i)
						assert.Contains(t, content.Prompts, "finalized prompt")
					} else {
						assert.NotContains(t, string(content.Transcript), `"finalized"`, "session %d must keep its transcript", i)
					}
				}
			})
		}
	}
}

// A sessions[] entry whose metadata path names no folder gives writers nothing
// to follow. Guessing the position is how the wrong session got overwritten,
// so each write that resolves every session's folder refuses and leaves the
// checkpoint as it was. Summary backfill touches only the latest session and
// is not affected by an earlier bad entry.
func TestGappedSessionFolders_InvalidMetadataPathRefusesWrites(t *testing.T) {
	t.Parallel()
	const invalidPath = "metadata.json"
	breakSess2 := func(entry map[string]any) {
		if metadata, ok := entry["metadata"].(string); ok && strings.Contains(metadata, "/2/") {
			entry["metadata"] = invalidPath
		}
	}
	cid := id.MustCheckpointID("ec38b74f08e3")
	writes := map[string]WriteRequest{
		"append":              gappedSessionWrite(cid, "sess-4", "prompt of sess-4"),
		"rewrite":             gappedSessionWrite(cid, "sess-3", "rewritten"),
		"transcript backfill": SessionTranscript{CheckpointID: cid, SessionID: "sess-3", Transcript: redact.AlreadyRedacted([]byte(`{"finalized":true}` + "\n"))},
	}
	for name, write := range writes {
		for _, fx := range gappedFixtures() {
			t.Run(fx.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				store := fx.build(t, cid, breakSess2)

				err := store.Write(ctx, write)
				require.ErrorContains(t, err, "invalid metadata path")

				summary, err := store.Read(ctx, cid)
				require.NoError(t, err)
				require.Len(t, summary.Sessions, 3, "no session was appended")
				assert.Equal(t, invalidPath, summary.Sessions[1].Metadata)
				content, err := store.ReadSessionContent(ctx, cid, 2)
				require.NoError(t, err)
				assert.Contains(t, string(content.Transcript), `"session":"sess-3"`, "sess-3 is untouched")
			})
		}
	}
}
