//go:build integration

package integration

// `git commit --amend -m` reports source "message", like an ordinary
// `commit -m`, so prepare-commit-msg cannot tell the amend by its source. A
// message that carries the amended commit's own trailer must keep it and get
// no second one; a trailer that is not the amended commit's own is still a
// link, and the commit gets a fresh trailer.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
)

// An author date in the past, so a later commit or `--reset-author` never
// lands in the same second as the commit made with it.
const amendMessagePastAuthorDate = "GIT_AUTHOR_DATE=@1700000000 +0000"

func TestTrailerAuthority_AmendWithMessageKeepingOwnTrailer(t *testing.T) {
	t.Parallel()

	// The agent rewords its own mid-turn commit, as Claude does to add a
	// Co-Authored-By line: the session is ACTIVE, so the fast path runs.
	t.Run("agent mid-turn", func(t *testing.T) {
		t.Parallel()
		env := NewFeatureBranchEnv(t)
		git := gitWithEntireCommitHooksEnv(t, env)
		amendMessageActiveTurn(env, "agent.txt", "agent work\n")
		own := amendMessageFirstCommit(t, env, git, nil, "agent.txt")

		out, err := git(nil, "commit", "--no-gpg-sign", "--amend", "-m",
			"Agent change\n\nEntire-Checkpoint: "+own+"\nCo-Authored-By: Agent <agent@example.com>")
		require.NoError(t, err, out)

		requireOnlyTrailer(t, env, own)
		require.True(t, advCheckpointStored(env, own), "the commit's checkpoint stays")
	})

	// The turn is over and more of its work is staged into the amend: content
	// detection finds new work, so the main path runs.
	t.Run("after the turn with more of its work staged", func(t *testing.T) {
		t.Parallel()
		env := NewFeatureBranchEnv(t)
		git := gitWithEntireCommitHooksEnv(t, env)
		sess := env.NewSession()
		require.NoError(t, env.SimulateUserPromptSubmitWithPromptAndTranscriptPath(sess.ID, "change two files", sess.TranscriptPath))
		env.WriteFile("first.txt", "first\n")
		env.WriteFile("second.txt", "second\n")
		sess.CreateTranscript("change two files", []FileChange{
			{Path: "first.txt", Content: "first\n"},
			{Path: "second.txt", Content: "second\n"},
		})
		require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
		own := amendMessageFirstCommit(t, env, git, nil, "first.txt")

		out, err := git(nil, "add", "second.txt")
		require.NoError(t, err, out)
		out, err = git(nil, "commit", "--no-gpg-sign", "--amend", "-m", "Both changes\n\nEntire-Checkpoint: "+own)
		require.NoError(t, err, out)

		requireOnlyTrailer(t, env, own)
		require.True(t, advCheckpointStored(env, own), "the commit's checkpoint stays")
	})
}

// `--reset-author` gives the amend a new author date, so nothing tells it from
// a new commit whose message names HEAD's checkpoint: it is stamped as one.
func TestTrailerAuthority_AmendResetAuthorWithMessageKeepingTrailer(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	git := gitWithEntireCommitHooksEnv(t, env)
	amendMessageActiveTurn(env, "agent.txt", "agent work\n")
	own := amendMessageFirstCommit(t, env, git, []string{amendMessagePastAuthorDate}, "agent.txt")

	out, err := git(nil, "commit", "--no-gpg-sign", "--amend", "--reset-author", "-m", "Agent change\n\nEntire-Checkpoint: "+own)
	require.NoError(t, err, out)

	final := env.GetCommitMessage(env.GetHeadHash())
	ids := trailers.ParseAllCheckpointsFromFinalTrailerBlock(final, "")
	require.Len(t, ids, 2, "an amend with a new author date is stamped like a new commit: %q", final)
	require.Equal(t, own, ids[0].String())
	require.True(t, advCheckpointStored(env, ids[1].String()), "the stamped trailer gets its checkpoint")
}

// HEAD was authored by someone else. Its trailer links their checkpoint, so an
// amend that keeps it and carries this user's session work is stamped like a
// new commit.
func TestTrailerAuthority_AmendOfAnotherAuthorsCommitWithMessageKeepingTrailer(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	git := gitWithEntireCommitHooksEnv(t, env)
	amendMessageActiveTurn(env, "agent.txt", "agent work\n")
	theirs := amendMessageFirstCommit(t, env, git,
		[]string{"GIT_AUTHOR_NAME=Teammate", "GIT_AUTHOR_EMAIL=teammate@example.com"}, "agent.txt")

	out, err := git(nil, "commit", "--no-gpg-sign", "--amend", "-m", "Agent change\n\nEntire-Checkpoint: "+theirs)
	require.NoError(t, err, out)

	final := env.GetCommitMessage(env.GetHeadHash())
	ids := trailers.ParseAllCheckpointsFromFinalTrailerBlock(final, "")
	require.Len(t, ids, 2, "an amend of another author's commit is stamped like a new commit: %q", final)
	require.Equal(t, theirs, ids[0].String())
	require.True(t, advCheckpointStored(env, ids[1].String()), "the stamped trailer gets its checkpoint")
}

// A new commit whose message names HEAD's checkpoint is not an amend: it gets
// a trailer of its own, and HEAD's checkpoint is left alone.
func TestTrailerAuthority_NewCommitWithMessageNamingHeadsTrailer(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	git := gitWithEntireCommitHooksEnv(t, env)
	authorityAgentTurn(env, "first.txt", "first\n")
	own := amendMessageFirstCommit(t, env, git, []string{amendMessagePastAuthorDate}, "first.txt")
	before, ok := checkpointBlob(env, own, paths.MetadataFileName)
	require.True(t, ok, "precondition: the first checkpoint is stored")

	authorityAgentTurn(env, "second.txt", "second\n")
	out, err := git(nil, "add", "second.txt")
	require.NoError(t, err, out)
	out, err = git(nil, "commit", "--no-gpg-sign", "-m", "Follow-up\n\nEntire-Checkpoint: "+own)
	require.NoError(t, err, out)

	final := env.GetCommitMessage(env.GetHeadHash())
	ids := trailers.ParseAllCheckpointsFromFinalTrailerBlock(final, "")
	require.Len(t, ids, 2, "prepare stamps its own trailer after the one the message names: %q", final)
	require.True(t, advCheckpointStored(env, ids[1].String()), "the follow-up's work is recorded in its own checkpoint")
	after, ok := checkpointBlob(env, own, paths.MetadataFileName)
	require.True(t, ok)
	require.Equal(t, before, after, "HEAD's checkpoint must not change")
}

// amendMessageActiveTurn starts an agent turn that writes path and leaves it
// running, so a commit made next is the agent's own mid-turn commit.
func amendMessageActiveTurn(env *TestEnv, path, content string) {
	env.T.Helper()
	sess := env.NewSession()
	require.NoError(env.T, env.SimulateUserPromptSubmitWithTranscriptPath(sess.ID, sess.TranscriptPath))
	env.WriteFile(path, content)
	sess.CreateTranscript("write "+path, []FileChange{{Path: path, Content: content}})
}

// amendMessageFirstCommit commits path with `-m` through real git and returns
// the checkpoint the hooks linked it to.
func amendMessageFirstCommit(t *testing.T, env *TestEnv, git func([]string, ...string) (string, error), extraEnv []string, path string) string {
	t.Helper()
	out, err := git(nil, "add", path)
	require.NoError(t, err, out)
	out, err = git(extraEnv, "commit", "--no-gpg-sign", "-m", "Agent change")
	require.NoError(t, err, out)
	own := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash())
	require.NotEmpty(t, own, "precondition: the first commit is linked")
	require.True(t, advCheckpointStored(env, own), "precondition: the first checkpoint is stored")
	return own
}

// requireOnlyTrailer requires HEAD's message to name want and no other
// checkpoint anywhere.
func requireOnlyTrailer(t *testing.T, env *TestEnv, want string) {
	t.Helper()
	final := env.GetCommitMessage(env.GetHeadHash())
	ids := trailers.ParseAllCheckpoints(final)
	require.Len(t, ids, 1, "the amend keeps its trailer and gets no second one: %q", final)
	require.Equal(t, want, ids[0].String(), "the amend keeps the amended commit's checkpoint: %q", final)
}
