package checkpoint

import (
	"context"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/redact"
	"github.com/go-git/go-git/v6"
)

// The session's client (the app it ran inside, e.g. T3 Code) is written to the
// per-session metadata next to the agent, and an unknown client leaves the
// field out entirely.
func TestWriteCommitted_ClientField(t *testing.T) {
	t.Parallel()

	stores := []struct {
		name     string
		newStore func(repo *git.Repository) sessionMetadataStore
	}{
		{
			name:     "git-branch store",
			newStore: func(repo *git.Repository) sessionMetadataStore { return NewGitStore(repo, DefaultV1Refs()) },
		},
		{
			name:     "git-refs store",
			newStore: func(repo *git.Repository) sessionMetadataStore { return newGitRefsStore(repo) },
		},
	}
	for _, st := range stores {
		for _, client := range []string{"t3code", ""} {
			t.Run(st.name+"/client="+client, func(t *testing.T) {
				t.Parallel()
				repo, _ := setupBranchTestRepo(t)
				store := st.newStore(repo)
				checkpointID := id.MustCheckpointID("d1d2d3d4d5d6")

				if err := store.Write(context.Background(), Session{
					CheckpointID:     checkpointID,
					SessionID:        "session-client",
					Strategy:         "manual-commit",
					Client:           client,
					Transcript:       redact.AlreadyRedacted([]byte(`{"message": "hi"}`)),
					CheckpointsCount: 1,
					AuthorName:       "Test Author",
					AuthorEmail:      "test@example.com",
				}); err != nil {
					t.Fatalf("Write() error = %v", err)
				}

				metadata, err := store.ReadSessionMetadata(context.Background(), checkpointID, 0)
				if err != nil {
					t.Fatalf("ReadSessionMetadata() error = %v", err)
				}
				if metadata.Client != client {
					t.Errorf("Client = %q, want %q", metadata.Client, client)
				}
			})
		}
	}
}
