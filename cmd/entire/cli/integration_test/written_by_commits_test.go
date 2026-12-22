//go:build integration

package integration

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The checkpoint records every commit whose post-commit wrote it, so the
// server can find each commit's output in the session log. An amend carrying
// new session work writes the checkpoint again and is appended; the original
// commit stays recorded. An amend with no new work writes nothing, so it is
// not recorded. None of it links a commit.
func TestWrittenByCommits_CommitThenAmend(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend

		sess := env.NewSession()
		agentTurn(t, env, sess, "first.go", "start the feature")
		env.GitCommitWithHooks("Add feature", "first.go")
		first := env.GetHeadHash()
		cpID := env.GetCheckpointIDFromCommitMessage(first)
		require.NotEmpty(t, cpID)

		summary := readSummaryAnyBackend(t, env, cpID)
		assert.Equal(t, []string{first}, summary.WrittenByCommits)
		assert.Empty(t, summary.LinkedCommits)
		assert.Empty(t, summary.CommitSHA)

		sameTurn(t, env, sess, "second.go", "continue the feature")
		amend(env, "second.go")
		amended := env.GetHeadHash()
		require.NotEqual(t, first, amended)
		require.Equal(t, cpID, env.GetCheckpointIDFromCommitMessage(amended), "the amend keeps the trailer")

		summary = readSummaryAnyBackend(t, env, cpID)
		require.Contains(t, summary.FilesTouched, "second.go", "sanity: the amend wrote the checkpoint again")
		assert.Equal(t, []string{first, amended}, summary.WrittenByCommits)
		assert.Empty(t, summary.LinkedCommits, "recording a commit never links it")

		before := env.GetHeadHash()
		env.GitCommitAmendWithHooks("Add feature (reworded)")
		env.GitPostRewriteWithHooks("amend", [2]string{before, env.GetHeadHash()})
		require.NotEqual(t, before, env.GetHeadHash())

		assert.Equal(t, []string{first, amended}, readSummaryAnyBackend(t, env, cpID).WrittenByCommits,
			"an amend without new session work does not write the checkpoint")
	})
}
