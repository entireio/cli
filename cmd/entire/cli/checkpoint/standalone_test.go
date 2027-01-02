package checkpoint

import (
	"context"
	"errors"
	"testing"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/x/plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/redact"
)

// newStandaloneTestRepo opens a fresh repository holding no Entire settings, as
// a hosted writer's temporary repository would.
func newStandaloneTestRepo(t *testing.T) *git.Repository {
	t.Helper()
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	return repo
}

func standaloneSession(cid id.CheckpointID) Session {
	return Session{
		CheckpointID: cid,
		SessionID:    "durable-session-1",
		CreatedAt:    time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC),
		Strategy:     "manual-commit",
		Agent:        types.AgentType("Pi"),
		Transcript:   redact.AlreadyRedacted([]byte(`{"type":"session","id":"durable-session-1"}` + "\n")),
		Prompts:      []string{"fix the bug"},
		AuthorName:   "Durable Session",
		AuthorEmail:  "durable@example.com",
	}
}

func checkpointCommit(t *testing.T, repo *git.Repository, cid id.CheckpointID) *object.Commit {
	t.Helper()
	name, err := LocalRefNameIn(repo, cid)
	require.NoError(t, err)
	ref, err := repo.Reference(name, true)
	require.NoError(t, err, "the write should create the checkpoint's ref")
	commit, err := repo.CommitObject(ref.Hash())
	require.NoError(t, err)
	return commit
}

func TestNewStandaloneRefsStore_WritesAndReadsBackAULIDCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newStandaloneTestRepo(t)
	store, err := NewStandaloneRefsStore(repo)
	require.NoError(t, err)

	cid, err := id.GenerateULID()
	require.NoError(t, err)
	require.NoError(t, store.Write(ctx, standaloneSession(cid)))

	commit := checkpointCommit(t, repo, cid)
	assert.Empty(t, commit.ParentHashes, "a new checkpoint's ref starts at a root commit")

	summary, err := store.Read(ctx, cid)
	require.NoError(t, err)
	require.NotNil(t, summary, "the store should read back the checkpoint it wrote")
	assert.Equal(t, cid, summary.CheckpointID)
	require.Len(t, summary.Sessions, 1)

	content, err := store.ReadSessionContent(ctx, cid, 0)
	require.NoError(t, err)
	assert.Equal(t, "durable-session-1", content.Metadata.SessionID)
	assert.Equal(t, types.AgentType("Pi"), content.Metadata.Agent)
}

func TestNewStandaloneRefsStore_DoesNotEnqueueForPush(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newStandaloneTestRepo(t)
	store, err := NewStandaloneRefsStore(repo)
	require.NoError(t, err)

	cid, err := id.GenerateULID()
	require.NoError(t, err)
	require.NoError(t, store.Write(ctx, standaloneSession(cid)))

	q, err := PushQueueForRepo(ctx, repo)
	require.NoError(t, err)
	queued, err := q.Peek()
	require.NoError(t, err)
	assert.Empty(t, queued, "a standalone write publishes its refs itself and must not fill the CLI's push queue")
}

func TestNewStandaloneRefsStore_RefusesTranscriptPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newStandaloneTestRepo(t)
	store, err := NewStandaloneRefsStore(repo)
	require.NoError(t, err)

	cid, err := id.GenerateULID()
	require.NoError(t, err)
	req := standaloneSession(cid)
	req.Transcript = redact.RedactedBytes{}
	req.TranscriptPath = "/does/not/matter.jsonl"

	err = store.Write(ctx, req)
	require.ErrorIs(t, err, errStandaloneTranscriptPath)

	name, nameErr := LocalRefNameIn(repo, cid)
	require.NoError(t, nameErr)
	_, refErr := repo.Reference(name, true)
	assert.Error(t, refErr, "a refused write must not create the checkpoint's ref")
}

func TestNewStandaloneRefsStore_RequiresRepository(t *testing.T) {
	t.Parallel()
	_, err := NewStandaloneRefsStore(nil)
	require.Error(t, err)
}

// The process's working directory is a checkout with signing on and a signer
// that would sign. A store from Open's backends signs there; a standalone store
// must neither sign nor consult the signer.
func TestNewStandaloneRefsStore_NeverSigns(t *testing.T) { //nolint:paralleltest // t.Chdir and objectSignerLoader are process-global
	setupSigningEnv(t, false)
	signerAsked := 0
	objectSignerLoader = func(context.Context) (plugin.Signer, bool) {
		signerAsked++
		return &stubSigner{sig: []byte("FAKESIG")}, true
	}
	ctx := context.Background()

	// Control: the same write through the CLI's own git-refs store signs, so
	// the assertions below can tell signing from its absence.
	cliRepo := newStandaloneTestRepo(t)
	cliStore := newGitRefsStore(cliRepo)
	cliCID, err := id.GenerateULID()
	require.NoError(t, err)
	require.NoError(t, cliStore.Write(ctx, standaloneSession(cliCID)))
	require.Contains(t, checkpointCommit(t, cliRepo, cliCID).Signature, "FAKESIG", "control: the CLI store should sign here")

	signerAsked = 0
	repo := newStandaloneTestRepo(t)
	store, err := NewStandaloneRefsStore(repo)
	require.NoError(t, err)
	cid, err := id.GenerateULID()
	require.NoError(t, err)
	require.NoError(t, store.Write(ctx, standaloneSession(cid)))

	assert.Empty(t, checkpointCommit(t, repo, cid).Signature, "a standalone write must leave its commit unsigned")
	assert.Zero(t, signerAsked, "a standalone write must not load the host's signer")
}

// Every write request a standalone store accepts, not only Session, leaves
// its commit unsigned, never loads the host's signer and queues nothing, in a
// working directory where the CLI's own store would sign.
func TestNewStandaloneRefsStore_EveryWriteRequestIsUnsignedAndUnqueued(t *testing.T) { //nolint:paralleltest // t.Chdir and objectSignerLoader are process-global
	setupSigningEnv(t, false)
	signerAsked := 0
	objectSignerLoader = func(context.Context) (plugin.Signer, bool) {
		signerAsked++
		return &stubSigner{sig: []byte("FAKESIG")}, true
	}
	ctx := context.Background()
	repo := newStandaloneTestRepo(t)
	store, err := NewStandaloneRefsStore(repo)
	require.NoError(t, err)

	cid, err := id.GenerateULID()
	require.NoError(t, err)
	reservedCID, err := id.GenerateULID()
	require.NoError(t, err)
	session := standaloneSession(cid)
	reserved := standaloneSession(reservedCID)

	steps := []struct {
		name string
		cid  id.CheckpointID
		req  WriteRequest
	}{
		{"Session", cid, session},
		{"ReservedSession", reservedCID, ReservedSession(reserved)},
		{"SessionTranscript", cid, SessionTranscript{
			CheckpointID: cid,
			SessionID:    session.SessionID,
			Transcript:   redact.AlreadyRedacted([]byte(`{"type":"session","id":"durable-session-1","final":true}` + "\n")),
			Prompts:      []string{"fix the bug", "and add a test"},
		}},
		{"SessionSummary", cid, SessionSummary{CheckpointID: cid, Summary: &Summary{Intent: "fix the bug"}}},
		{"Tasks", cid, Tasks{CheckpointID: cid, Tasks: []TaskPayload{{
			ToolUseID:                   "toolu_1",
			AgentID:                     "agent1",
			TranscriptUnavailableReason: "no subagent transcript in a durable session",
		}}}},
	}
	for _, step := range steps {
		before := checkpointTipOrZero(t, repo, step.cid)
		require.NoError(t, store.Write(ctx, step.req), step.name)
		commit := checkpointCommit(t, repo, step.cid)
		require.NotEqual(t, before, commit.Hash, "%s should add a commit to its checkpoint's ref", step.name)
		assert.Empty(t, commit.Signature, "%s must leave its commit unsigned", step.name)
	}
	assert.Zero(t, signerAsked, "no standalone write may load the host's signer")

	q, err := PushQueueForRepo(ctx, repo)
	require.NoError(t, err)
	queued, err := q.Peek()
	require.NoError(t, err)
	assert.Empty(t, queued, "no standalone write may fill the CLI's push queue")
}

// checkpointTipOrZero returns the commit a checkpoint's ref points at, or the
// zero hash while the checkpoint has no ref.
func checkpointTipOrZero(t *testing.T, repo *git.Repository, cid id.CheckpointID) plumbing.Hash {
	t.Helper()
	name, err := LocalRefNameIn(repo, cid)
	require.NoError(t, err)
	ref, err := repo.Reference(name, true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return plumbing.ZeroHash
	}
	require.NoError(t, err)
	return ref.Hash()
}

func TestCommitSigningSkipped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	assert.False(t, commitSigningSkipped(ctx))
	assert.True(t, commitSigningSkipped(withoutCommitSigning(ctx)))
	assert.NoError(t, standaloneWriteError(WriteOptions{}))
}
