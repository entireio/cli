package strategy

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runCommitMsgCapturingStderr runs the commit-msg hook in dir for a message
// without a checkpoint trailer and returns what it printed.
// Swaps stderrWriter and changes directory: do NOT add t.Parallel().
func runCommitMsgCapturingStderr(t *testing.T, dir string) string {
	t.Helper()
	t.Chdir(dir)
	var buf bytes.Buffer
	old := stderrWriter
	stderrWriter = &buf
	t.Cleanup(func() { stderrWriter = old })

	msgFile := filepath.Join(t.TempDir(), "COMMIT_EDITMSG")
	require.NoError(t, os.WriteFile(msgFile, []byte("Add README\n"), 0o600))
	require.NoError(t, (&ManualCommitStrategy{}).CommitMsg(context.Background(), msgFile))
	return buf.String()
}

func initEmptyRepo(t *testing.T) (string, *git.Repository) {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	require.NoError(t, err)
	return dir, repo
}

func TestCommitMsg_FirstCommitByAgentPrintsNotice(t *testing.T) {
	clearCallerSessionEnv(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "0fba196e-4834-4341-8eaf-ce4c027b58f0")
	dir, _ := initEmptyRepo(t)

	assert.Equal(t, firstCommitNotice+"\n", runCommitMsgCapturingStderr(t, dir))
}

func TestCommitMsg_FirstCommitWithoutAgentIsSilent(t *testing.T) {
	clearCallerSessionEnv(t)
	dir, _ := initEmptyRepo(t)

	assert.Empty(t, runCommitMsgCapturingStderr(t, dir),
		"with no agent session there is no checkpoint to miss")
}

func TestCommitMsg_LaterCommitByAgentIsSilent(t *testing.T) {
	clearCallerSessionEnv(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "0fba196e-4834-4341-8eaf-ce4c027b58f0")
	dir, repo := initEmptyRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644))
	wt, err := repo.Worktree()
	require.NoError(t, err)
	_, err = wt.Add("README.md")
	require.NoError(t, err)
	_, err = wt.Commit("first", &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@test.com", When: time.Now()},
	})
	require.NoError(t, err)

	assert.Empty(t, runCommitMsgCapturingStderr(t, dir),
		"only the first commit misses its checkpoint")
}
