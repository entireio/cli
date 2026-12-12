package checkpoint

import (
	"testing"

	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/redact"
)

func TestMatchJSONLHistory(t *testing.T) {
	t.Parallel()
	const a = "{\"id\":1}\n"
	const b = "{\"id\":2}\n"
	for _, tc := range []struct {
		name, stored, replacement string
		reject                    bool
	}{
		{"empty provisional", "", b, false},
		{"identical", a, a, false},
		{"inserted", a + a, a + b + a, false},
		{"line endings", a + b, "{\"id\":1}\r\n\n{\"id\":2}", false},
		{"partial tail completed", a + "{\"id\":", a + b, false},
		{"partial tail lost", a + "{\"other\":", a + b, true},
		{"missing middle", a + b + a, a + a, true},
		{"reordered", a + b, b + a, true},
		{"duplicate lost", a + a, a + b, true},
		{"empty replacement", a, "", true},
		{"not a line boundary", `{"id":1}`, `{"id":1}garbage`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := MatchJSONLHistory([]byte(tc.stored), []byte(tc.replacement))
			if tc.reject {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGuardedBackfillPreservesSession(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"git-refs", "git-branch"} {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			repo := setupTestRepo(t)
			cid := id.MustCheckpointID("a1b2c3d4e5f6")
			var store PersistentStore = NewGitStore(repo, DefaultV1Refs())
			ref := DefaultV1Refs().Primary
			if backend == "git-refs" {
				store = newGitRefsStore(repo)
				ref = mustRefName(t, cid)
			}
			raw, _ := claudeTranscriptWithImage(t)
			stored, assets := externalize(t, raw)
			session := gappedSessionWrite(cid, "target", "saved prompt")
			session.Agent = agent.AgentTypeClaudeCode
			session.Transcript = redact.AlreadyRedacted(stored)
			session.Assets = assets
			require.NoError(t, store.Write(ctx, session))
			require.NoError(t, store.Write(ctx, gappedSessionWrite(cid, "other", "other prompt")))
			before, err := repo.Reference(ref, true)
			require.NoError(t, err)

			update := SessionTranscript{
				CheckpointID: cid, SessionID: "target", RequireJSONLHistory: true,
				Transcript: redact.AlreadyRedacted([]byte(`{"type":"system","subtype":"compact_boundary"}`)),
				Prompts:    []string{"replacement"},
			}
			require.ErrorContains(t, store.Write(ctx, update), "previously captured")
			update.SessionID = "missing"
			require.ErrorContains(t, store.Write(ctx, update), "unmatched session")
			after, err := repo.Reference(ref, true)
			require.NoError(t, err)
			require.Equal(t, before.Hash(), after.Hash(), "no changes to either session, assets or metadata")
			content, err := store.ReadSessionContent(ctx, cid, 0)
			require.NoError(t, err)
			require.Equal(t, raw, content.Transcript)
			require.Contains(t, content.Prompts, "saved prompt")

			update.SessionID = "target"
			update.Assets = assets
			update.Transcript = redact.AlreadyRedacted(append(stored, []byte("\n{\"type\":\"system\"}\n")...))
			require.NoError(t, store.Write(ctx, update))
			content, err = store.ReadSessionContent(ctx, cid, 0)
			require.NoError(t, err)
			require.Contains(t, string(content.Transcript), `"system"`)
		})
	}
}

func TestCheckTranscriptHistoryChunks(t *testing.T) {
	t.Parallel()
	repo := mustInitBareRepo(t)
	const record = `{"message":"repeat"}`
	chunk := func(name string) object.TreeEntry {
		return object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: storeBlob(t, repo, record)}
	}
	tree := func(names ...string) *FetchingTree {
		var entries []object.TreeEntry
		for _, name := range names {
			entries = append(entries, chunk(name))
		}
		return NewFetchingTree(t.Context(), mustTreeObject(t, repo, mustStoreTree(t, repo, entries)), repo.Storer, nil)
	}
	const base = paths.TranscriptFileName
	both := []byte(record + "\n" + record)
	split := tree(base, base+".001")
	require.NoError(t, checkTranscriptHistory(t.Context(), split, both))
	require.Error(t, checkTranscriptHistory(t.Context(), split, []byte(record)))
	require.Error(t, checkTranscriptHistory(t.Context(), tree(base, base+".002"), both))
	require.Error(t, checkTranscriptHistory(t.Context(), tree(paths.TranscriptFileNameLegacy), nil))
}
