//go:build integration

package integration

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// An agent's amend in the same turn writes the session's checkpoint again after
// the first commit used up prompt.txt. The prompt that commit recorded must stay.
func TestAgentAmend_KeepsEarlierPrompts(t *testing.T) {
	t.Parallel()
	const first = "start the feature"

	tests := []struct {
		name string
		// leftover keeps a file uncommitted, so prompt.txt survives the amend.
		leftover bool
	}{
		{name: "all committed"},
		{name: "work left", leftover: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ForEachBackend(t, func(t *testing.T, backend string) {
				env := NewFeatureBranchEnv(t)
				env.CheckpointStore = backend
				sess := env.NewSession()
				env.ExtraEnv = append(env.ExtraEnv, "CLAUDE_CODE_SESSION_ID="+sess.ID)
				b := sess.TranscriptBuilder
				write := func(file string) {
					env.WriteFile(file, "package main\n")
					b.AddToolResult(b.AddToolUse("Write", file, "package main\n"))
					require.NoError(t, b.WriteToFile(sess.TranscriptPath))
				}

				require.NoError(t, env.SimulateUserPromptSubmitWithPromptAndTranscriptPath(sess.ID, first, sess.TranscriptPath))
				b.AddUserMessage(first)
				write("first.go")
				env.GitAdd("first.go")
				gitCommitWithHooksAsAgentCLI(t, env, "Add feature", "message")
				cpID := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash())
				require.Equal(t, []string{first}, storedPrompts(t, env, cpID))

				write("second.go")
				if tt.leftover {
					write("left.go")
				}
				env.GitAdd("second.go")
				gitCommitWithHooksAsAgentCLI(t, env, env.GetCommitMessage(env.GetHeadHash()), "commit", "--amend")
				require.Equal(t, cpID, env.GetCheckpointIDFromCommitMessage(env.GetHeadHash()), "the amend keeps the trailer")
				require.Contains(t, readSummaryAnyBackend(t, env, cpID).FilesTouched, "second.go", "sanity: the amend wrote the checkpoint again")
				require.Equal(t, []string{first}, storedPrompts(t, env, cpID), "after the amend")

				require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
				require.Equal(t, []string{first}, storedPrompts(t, env, cpID), "after the turn ends")
			})
		})
	}
}

// storedPrompts returns the prompts the checkpoint's only session records.
func storedPrompts(t *testing.T, env *TestEnv, checkpointID string) []string {
	t.Helper()
	summary := readSummaryAnyBackend(t, env, checkpointID)
	require.Len(t, summary.Sessions, 1)
	path := strings.TrimPrefix(summary.Sessions[0].Prompt, "/")
	if path == "" {
		return nil
	}
	if env.usingGitRefs() {
		return checkpoint.SplitPromptContent(testutil.RunGit(t, env.RepoDir, "show", checkpointRefName(checkpointID)+":"+path))
	}
	content, found := env.ReadFileFromBranch(paths.MetadataBranchName, path)
	require.True(t, found, "prompts of %s", checkpointID)
	return checkpoint.SplitPromptContent(content)
}
