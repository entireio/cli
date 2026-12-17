package checkpoint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionRefName_HashedMonthPrefixed(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, time.December, 31, 23, 59, 0, 0, time.UTC)
	ref, err := SessionRefName("sess-1", started)
	require.NoError(t, err)
	sum := sha256.Sum256([]byte("sess-1"))
	assert.Equal(t, plumbing.ReferenceName("refs/entire/sessions/202612/"+hex.EncodeToString(sum[:])), ref)
	assert.NotContains(t, ref.String(), "sess-1", "the session ID must not appear in the ref name")
}

func TestSessionRefName_RejectsInvalidSessionID(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"", "../x", "a/b"} {
		_, err := SessionRefName(id, time.Now())
		assert.Error(t, err, "session ID %q", id)
	}
}

// newBareStore creates an empty bare repository for a test.
func newBareStore(t *testing.T) (*git.Repository, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dir = filepath.Join(dir, "sessions.git")
	out, err := exec.CommandContext(t.Context(), "git", "init", "--bare", "--quiet", dir).CombinedOutput()
	require.NoError(t, err, string(out))
	repo, err := gitrepo.OpenPath(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.Close() })
	return repo, dir
}

func lines(n int, from int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, `{"n":%d}`+"\n", from+i)
	}
	return b.String()
}

func content(transcript string) SessionRefContent {
	return SessionRefContent{
		SessionID:  "sess-1",
		Agent:      "Claude Code",
		StartedAt:  time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC),
		Prompt:     "hello",
		Transcript: redact.AlreadyRedacted([]byte(transcript)),
	}
}

type storedSession struct {
	meta   SessionRefMetadata
	chunks []string
	commit *object.Commit
}

func readStored(t *testing.T, repo *git.Repository, ref plumbing.ReferenceName) storedSession {
	t.Helper()
	r, err := repo.Reference(ref, true)
	require.NoError(t, err)
	commit, err := repo.CommitObject(r.Hash())
	require.NoError(t, err)
	tree, err := commit.Tree()
	require.NoError(t, err)
	f, err := tree.File(sessionMetadataFile)
	require.NoError(t, err)
	raw, err := f.Contents()
	require.NoError(t, err)
	var s storedSession
	require.NoError(t, json.Unmarshal([]byte(raw), &s.meta))
	sub, err := tree.Tree(sessionTranscriptDir)
	require.NoError(t, err)
	for _, e := range sub.Entries {
		blob, err := repo.BlobObject(e.Hash)
		require.NoError(t, err)
		rd, err := blob.Reader()
		require.NoError(t, err)
		data, err := io.ReadAll(rd)
		require.NoError(t, err)
		_ = rd.Close()
		s.chunks = append(s.chunks, string(data))
	}
	s.commit = commit
	return s
}

func TestWriteSessionRef_AppendsChunksWithFastForwardParents(t *testing.T) {
	t.Parallel()
	repo, _ := newBareStore(t)
	ctx := context.Background()
	ref, err := SessionRefName("sess-1", content("").StartedAt)
	require.NoError(t, err)

	wrote, err := WriteSessionRef(ctx, repo, ref, content(lines(3, 0)))
	require.NoError(t, err)
	require.True(t, wrote)
	first := readStored(t, repo, ref)
	assert.Equal(t, []string{lines(3, 0)}, first.chunks)
	assert.Equal(t, 3, first.meta.Lines)
	assert.Equal(t, "sess-1", first.meta.SessionID)
	assert.Empty(t, first.commit.ParentHashes)

	later := content(lines(5, 0))
	later.StartedAt = later.StartedAt.Add(48 * time.Hour)
	wrote, err = WriteSessionRef(ctx, repo, ref, later)
	require.NoError(t, err)
	require.True(t, wrote)
	second := readStored(t, repo, ref)
	assert.True(t, second.meta.StartedAt.Equal(first.meta.StartedAt), "the first start time stays")
	assert.Equal(t, []string{lines(3, 0), lines(2, 3)}, second.chunks, "only the new lines become a new chunk")
	assert.Equal(t, 5, second.meta.Lines)
	assert.Equal(t, []plumbing.Hash{first.commit.Hash}, second.commit.ParentHashes, "each commit's parent is the previous tip")
	sum := sha256.Sum256([]byte(lines(5, 0)))
	assert.Equal(t, hex.EncodeToString(sum[:]), second.meta.PrefixSHA256)
}

func TestWriteSessionRef_SkipsUnchangedTree(t *testing.T) {
	t.Parallel()
	repo, _ := newBareStore(t)
	ctx := context.Background()
	ref, err := SessionRefName("sess-1", content("").StartedAt)
	require.NoError(t, err)
	c := content(lines(2, 0))
	_, err = WriteSessionRef(ctx, repo, ref, c)
	require.NoError(t, err)
	before := readStored(t, repo, ref)

	c.Now = time.Now().Add(time.Hour)
	wrote, err := WriteSessionRef(ctx, repo, ref, c)
	require.NoError(t, err)
	assert.False(t, wrote, "nothing changed: no commit")
	assert.Equal(t, before.commit.Hash, readStored(t, repo, ref).commit.Hash)

	c.Ended = true
	wrote, err = WriteSessionRef(ctx, repo, ref, c)
	require.NoError(t, err)
	assert.True(t, wrote, "a metadata change is a change")
}

func TestWriteSessionRef_RewritesWhenPrefixChanges(t *testing.T) {
	t.Parallel()
	repo, _ := newBareStore(t)
	ctx := context.Background()
	ref, err := SessionRefName("sess-1", content("").StartedAt)
	require.NoError(t, err)
	_, err = WriteSessionRef(ctx, repo, ref, content(lines(3, 0)))
	require.NoError(t, err)
	_, err = WriteSessionRef(ctx, repo, ref, content(lines(3, 0)+lines(1, 3)))
	require.NoError(t, err)

	regenerated := lines(2, 100)
	wrote, err := WriteSessionRef(ctx, repo, ref, content(regenerated))
	require.NoError(t, err)
	require.True(t, wrote)
	got := readStored(t, repo, ref)
	assert.Equal(t, []string{regenerated}, got.chunks, "a changed prefix rewrites every chunk")
	assert.Equal(t, 2, got.meta.Lines)
}

func TestWriteSessionRef_RewritesWhenRulesetChanges(t *testing.T) {
	t.Parallel()
	repo, _ := newBareStore(t)
	ctx := context.Background()
	ref, err := SessionRefName("sess-1", content("").StartedAt)
	require.NoError(t, err)
	_, err = WriteSessionRef(ctx, repo, ref, content(lines(1, 0)))
	require.NoError(t, err)
	_, err = WriteSessionRef(ctx, repo, ref, content(lines(2, 0)))
	require.NoError(t, err)
	require.Len(t, readStored(t, repo, ref).chunks, 2)

	c := content(lines(3, 0))
	c.Ruleset = "a different ruleset"
	_, err = WriteSessionRef(ctx, repo, ref, c)
	require.NoError(t, err)
	got := readStored(t, repo, ref)
	assert.Equal(t, []string{lines(3, 0)}, got.chunks, "a new ruleset rewrites every chunk once")
	assert.Equal(t, "a different ruleset", got.meta.RedactionRuleset)
}

// Not parallel: it lowers the package-wide chunk cap, since 256 writes
// (each a git update-ref) take seconds.
func TestWriteSessionRef_MergesChunksPastTheCap(t *testing.T) {
	saved := maxSessionChunks
	maxSessionChunks = 4
	t.Cleanup(func() { maxSessionChunks = saved })
	repo, _ := newBareStore(t)
	ctx := context.Background()
	ref, err := SessionRefName("sess-1", content("").StartedAt)
	require.NoError(t, err)
	for n := 1; n <= maxSessionChunks; n++ {
		_, err = WriteSessionRef(ctx, repo, ref, content(lines(n, 0)))
		require.NoError(t, err)
	}
	require.Len(t, readStored(t, repo, ref).chunks, maxSessionChunks)

	_, err = WriteSessionRef(ctx, repo, ref, content(lines(maxSessionChunks+1, 0)))
	require.NoError(t, err)
	got := readStored(t, repo, ref)
	assert.Equal(t, []string{lines(maxSessionChunks+1, 0)}, got.chunks, "past the cap the chunks merge into fewer, larger ones")
}

func TestSplitSessionChunks_BoundsChunkSize(t *testing.T) {
	t.Parallel()
	in := []byte(lines(10, 0))
	lineLen := len(`{"n":0}` + "\n")
	chunks := splitSessionChunks(in, 3*lineLen)
	require.Len(t, chunks, 4)
	assert.Equal(t, string(in), strings.Join(stringsOf(chunks), ""))
	// A line longer than the bound is a chunk of its own.
	long := strings.Repeat("x", 50) + "\n"
	chunks = splitSessionChunks([]byte(long+"y\n"), 10)
	assert.Equal(t, []string{long, "y\n"}, stringsOf(chunks))
}

func stringsOf(b [][]byte) []string {
	out := make([]string, len(b))
	for i := range b {
		out[i] = string(b[i])
	}
	return out
}

func TestFindSessionRef_ReusesAnExistingMonth(t *testing.T) {
	t.Parallel()
	repo, dir := newBareStore(t)
	ctx := context.Background()
	november := time.Date(2026, time.November, 30, 23, 0, 0, 0, time.UTC)
	ref, err := SessionRefName("sess-1", november)
	require.NoError(t, err)
	_, err = WriteSessionRef(ctx, repo, ref, content(lines(1, 0)))
	require.NoError(t, err)

	got, err := ResolveSessionRef(ctx, dir, "sess-1", time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	assert.Equal(t, ref, got, "a session that crosses a month keeps its first ref")

	other, err := ResolveSessionRef(ctx, dir, "sess-2", november)
	require.NoError(t, err)
	want, err := SessionRefName("sess-2", november)
	require.NoError(t, err)
	assert.Equal(t, want, other)
}

// The redaction prefix cache lives in a bare store's own directory.
func TestRedactTranscriptCached_BareRepository(t *testing.T) {
	t.Parallel()
	repo, dir := newBareStore(t)
	cache := repoRedactCache(repo)
	require.NotNil(t, cache)
	assert.Equal(t, filepath.Join(dir, RedactCacheDirName), cache.dir)
	_ = cache.root.Close()
}

// Concurrent writers to one session ref all land: each serializes on the
// ref's writer lock and rebuilds from the tip it finds, so none fails on a
// moved ref.
func TestWriteSessionRef_ConcurrentWritersAllLand(t *testing.T) {
	t.Parallel()
	_, dir := newBareStore(t)
	ref, err := SessionRefName("sess-1", content("").StartedAt)
	require.NoError(t, err)
	const writers = 8
	errs := make(chan error, writers)
	for i := range writers {
		go func() {
			repo, err := gitrepo.OpenPath(dir)
			if err != nil {
				errs <- err
				return
			}
			defer repo.Close()
			_, err = WriteSessionRef(context.Background(), repo, ref, content(lines(i+1, 0)))
			errs <- err
		}()
	}
	for range writers {
		require.NoError(t, <-errs)
	}
	repo, err := gitrepo.OpenPath(dir)
	require.NoError(t, err)
	defer repo.Close()
	commits := 0
	for c := readStored(t, repo, ref).commit; ; commits++ {
		if len(c.ParentHashes) == 0 {
			break
		}
		require.Len(t, c.ParentHashes, 1)
		c, err = repo.CommitObject(c.ParentHashes[0])
		require.NoError(t, err)
	}
	assert.Equal(t, writers-1, commits, "every write is one commit on a linear history")
}

// Recovering lost local history writes the local tree as one commit on top of
// the remote tip, so the next push fast-forwards and the remote's commits stay
// in its history.
func TestRebaseSessionRef_WritesLocalTreeOnRemoteTip(t *testing.T) {
	t.Parallel()
	repo, _ := newBareStore(t)
	ctx := context.Background()
	ref, err := SessionRefName("sess-1", content("").StartedAt)
	require.NoError(t, err)
	remoteRef := plumbing.ReferenceName("refs/entire-fetch-tmp/remote")
	_, err = WriteSessionRef(ctx, repo, remoteRef, content(lines(2, 100)))
	require.NoError(t, err)
	remoteTip := readStored(t, repo, remoteRef).commit
	_, err = WriteSessionRef(ctx, repo, ref, content(lines(4, 0)))
	require.NoError(t, err)
	local := readStored(t, repo, ref)

	got, err := RebaseSessionRef(ctx, repo, ref, remoteTip.Hash)
	require.NoError(t, err)
	rebased := readStored(t, repo, ref)
	assert.Equal(t, got, rebased.commit.Hash)
	assert.Equal(t, []plumbing.Hash{remoteTip.Hash}, rebased.commit.ParentHashes)
	assert.Equal(t, local.commit.TreeHash, rebased.commit.TreeHash, "the local tree is kept whole")

	// The next write appends on top of the rebased tip.
	_, err = WriteSessionRef(ctx, repo, ref, content(lines(5, 0)))
	require.NoError(t, err)
	assert.Equal(t, []plumbing.Hash{got}, readStored(t, repo, ref).commit.ParentHashes)
}

func TestRebaseSessionRef_MissingRef(t *testing.T) {
	t.Parallel()
	repo, _ := newBareStore(t)
	ref, err := SessionRefName("sess-1", content("").StartedAt)
	require.NoError(t, err)
	_, err = RebaseSessionRef(context.Background(), repo, ref, plumbing.ZeroHash)
	require.Error(t, err)
}
