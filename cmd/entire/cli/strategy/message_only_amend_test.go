package strategy

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

// Real git commits give post-commit the same HEAD reflog as an agent's
// "commit --amend -m", which prepare-commit-msg sees as source "message".
func TestMessageOnlyAmendPrompts(t *testing.T) {
	for _, scenario := range []string{
		"same turn", "different turn", "different tree", "ordinary commit",
		"multiple trailers", "multiple prompts", "new prompt", "deleted checkpoint", "missing transcript",
	} {
		t.Run(scenario, func(t *testing.T) {
			dir := wholeCommitCreditFixture(t)
			t.Setenv("ENTIRE_TEST_TTY", "0")
			ctx := t.Context()
			const sessionID = "amend-session"
			prompt := "Add a delivery window test"
			if scenario == "multiple prompts" {
				prompt += checkpoint.PromptSeparator + "Another request"
			}
			s := &ManualCommitStrategy{}
			metadataDir := paths.SessionMetadataDirFromSessionID(sessionID)
			transcript := filepath.Join(metadataDir, paths.TranscriptFileName)
			require.NoError(t, s.startTurn(ctx, sessionID, "Devin", filepath.Join(dir, transcript), prompt, ""))
			saveStepWithNewFiles(t, s, dir, sessionID, "delivery.test.mjs")
			promptFile := filepath.Join(metadataDir, paths.PromptFileName)
			testutil.WriteFile(t, dir, promptFile, prompt)
			repo, err := OpenRepository(ctx)
			require.NoError(t, err)
			defer repo.Close()
			store, err := s.getPersistentStore(ctx, repo)
			require.NoError(t, err)
			commit := func(args []string, msg string) (id.CheckpointID, string) {
				t.Helper()
				message := advPrepare(t, msg, "message")
				ids := LinkedCheckpoints(ctx, message)
				require.Len(t, ids, 1)
				cp := ids[0]
				if scenario == "multiple trailers" && slices.Contains(args, "--amend") {
					message = strings.TrimSpace(message) + "\nEntire-Checkpoint: " + advCheckpointC
				}
				testutil.RunGit(t, dir, append(args, "-m", message)...)
				require.NoError(t, s.PostCommit(ctx))
				got, err := store.ReadSessionPrompts(ctx, cp, 0)
				require.NoError(t, err)
				return cp, strings.TrimSpace(got)
			}
			testutil.GitAdd(t, dir, "delivery.test.mjs")
			old, first := commit([]string{"commit"}, "add test")
			require.Equal(t, prompt, first)
			state, err := s.loadSessionState(ctx, sessionID)
			require.NoError(t, err)
			require.NotEmpty(t, state.TurnID)
			require.Equal(t, old, state.LastCheckpointID)
			require.NoFileExists(t, filepath.Join(dir, promptFile))
			if scenario != "missing transcript" {
				testutil.WriteFile(t, dir, transcript, testTranscriptPromptResponse)
			}
			args := []string{"commit", "--amend"}
			msg, want := "add test with attribution", ""
			switch scenario {
			case "same turn":
				want = prompt
			case "different turn":
				state.TurnID = "later-turn"
				require.NoError(t, s.saveSessionState(ctx, state))
			case "different tree":
				testutil.WriteFile(t, dir, "delivery.test.mjs", "more work")
				testutil.GitAdd(t, dir, "delivery.test.mjs")
			case "ordinary commit":
				args = []string{"commit", "--allow-empty"}
			case "deleted checkpoint":
				recordDeleted(t, old)
			case "new prompt":
				want = "New instructions"
				testutil.WriteFile(t, dir, promptFile, want)
			}
			next, got := commit(args, msg)
			require.NotEqual(t, old, next)
			require.Equal(t, want, got)
			if scenario == "same turn" {
				// Turn end refreshes both transcripts and must keep the prompt.
				state, err = s.loadSessionState(ctx, sessionID)
				require.NoError(t, err)
				testutil.WriteFile(t, dir, transcript, testTranscriptPromptResponse)
				require.NoError(t, s.HandleTurnEnd(ctx, state, time.Time{}))
				require.Empty(t, state.TurnCheckpointIDs)
				final, err := store.ReadSessionPrompts(ctx, next, 0)
				require.NoError(t, err)
				require.Equal(t, prompt, strings.TrimSpace(final))
			}
		})
	}
}
