package checkpoint

import (
	"fmt"
	"testing"

	git "github.com/go-git/go-git/v6"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/redact"
)

// BenchmarkReadAllSessionMetadata measures what explain, resume, attach and
// the token reports do for every checkpoint they show: read the metadata of
// each session. 61 sessions is the largest checkpoint in entireio/cli.
func BenchmarkReadAllSessionMetadata(b *testing.B) {
	for _, n := range []int{1, 8, 61} {
		b.Run(fmt.Sprintf("sessions=%d", n), func(b *testing.B) {
			store, cid := sessionReadBenchStore(b, n)
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				for i := range n {
					if _, err := store.ReadSessionMetadata(ctx, cid, i); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

// BenchmarkReadSessionsMetadata is the same workload through the one-pass
// read the callers use.
func BenchmarkReadSessionsMetadata(b *testing.B) {
	for _, n := range []int{1, 8, 61} {
		b.Run(fmt.Sprintf("sessions=%d", n), func(b *testing.B) {
			store, cid := sessionReadBenchStore(b, n)
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				results, err := store.ReadSessionsMetadata(ctx, cid)
				if err != nil || len(results) != n {
					b.Fatalf("read %d sessions, want %d: %v", len(results), n, err)
				}
			}
		})
	}
}

func sessionReadBenchStore(b *testing.B, sessions int) (*GitStore, id.CheckpointID) {
	b.Helper()
	repo, err := git.PlainInit(b.TempDir(), false)
	if err != nil {
		b.Fatal(err)
	}
	store := NewGitStore(repo, DefaultV1Refs())
	cid := id.MustCheckpointID("7b7c2be8a262")
	for i := range sessions {
		sessionID := fmt.Sprintf("sess-%d", i)
		if err := store.Write(b.Context(), Session{
			CheckpointID:     cid,
			SessionID:        sessionID,
			Strategy:         "manual-commit",
			Transcript:       redact.AlreadyRedacted([]byte(`{"session":"` + sessionID + `"}` + "\n")),
			Prompts:          []string{"prompt of " + sessionID},
			FilesTouched:     []string{sessionID + ".go"},
			CheckpointsCount: 1,
			AuthorName:       "Bench Author",
			AuthorEmail:      "bench@example.com",
		}); err != nil {
			b.Fatal(err)
		}
	}
	return store, cid
}
