//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/paths"

	"github.com/stretchr/testify/require"
)

const (
	piSQLiteSessionID = "0198c2d4-5e6f-7a8b-9c0d-1e2f3a4b5c6d"
	piSQLitePrompt    = "add a file"
	piSQLiteContent   = "SQLite format 3\x00\x10\x00\x01\x01\n{\"role\":\"user\"}\n\x00\x00"
)

// piSQLiteSession is a Pi session whose host keeps it in a SQLite file and
// reports that file as the session file.
type piSQLiteSession struct {
	env  *TestEnv
	file string
}

func newPiSQLiteSession(t *testing.T) piSQLiteSession {
	t.Helper()
	file := filepath.Join(t.TempDir(), piSQLiteSessionID+".sqlite")
	require.NoError(t, os.WriteFile(file, []byte(piSQLiteContent), 0o600))
	return piSQLiteSession{env: NewRepoWithCommit(t), file: file}
}

func (s piSQLiteSession) hook(t *testing.T, name string) {
	t.Helper()
	in, err := json.Marshal(map[string]any{
		"type": name, "cwd": s.env.RepoDir, "session_id": piSQLiteSessionID,
		"session_file": s.file, "prompt": piSQLitePrompt,
	})
	require.NoError(t, err)
	out := NewHookRunner(s.env.RepoDir, s.env.ClaudeProjectDir, t).runAgentHookWithOutput("pi", name, in)
	require.NoError(t, out.Err, "pi hook %s: %s", name, out.Stderr)
}

// turn runs one whole turn that writes file.
func (s piSQLiteSession) turn(t *testing.T, file string) {
	t.Helper()
	s.hook(t, "before_agent_start")
	s.env.WriteFile(file, "content\n")
	s.hook(t, "agent_end")
	s.env.AssertTurnEndRecorded(piSQLiteSessionID, file)
}

func (s piSQLiteSession) storedCopy() string {
	return filepath.Join(s.env.RepoDir, filepath.FromSlash(paths.SessionMetadataDirFromSessionID(piSQLiteSessionID)), paths.TranscriptFileName)
}

// assertCheckpointWithoutTranscript checks that HEAD's checkpoint exists with
// the turn's file and prompt, and that it holds no transcript.
func (s piSQLiteSession) assertCheckpointWithoutTranscript(t *testing.T, file string) {
	t.Helper()
	checkpointID := s.env.GetCheckpointIDFromCommitMessage(s.env.GetHeadHash())
	require.NotEmpty(t, checkpointID, "the commit must be linked to a checkpoint")
	v := CheckpointValidation{CheckpointID: checkpointID, SessionID: piSQLiteSessionID, FilesTouched: []string{file}}
	s.env.validateCheckpointSummary(v)
	s.env.validateSessionMetadata(v)
	s.env.validatePromptContent(checkpointID, []string{piSQLitePrompt})
	_, found := s.env.ReadFileFromBranch(paths.MetadataBranchName, SessionFilePath(checkpointID, paths.TranscriptFileName))
	require.False(t, found, "the checkpoint must hold no transcript")
}

func TestPiSQLiteSession_CommitAfterTurn(t *testing.T) {
	t.Parallel()
	s := newPiSQLiteSession(t)

	for _, file := range []string{"a.txt", "b.txt"} {
		s.turn(t, file)
		require.NoFileExists(t, s.storedCopy())
		s.env.GitCommitWithHooks("add "+file, file)
		s.assertCheckpointWithoutTranscript(t, file)
	}
}

func TestPiSQLiteSession_AgentCommitMidTurn(t *testing.T) {
	t.Parallel()
	s := newPiSQLiteSession(t)

	s.hook(t, "before_agent_start")
	s.env.WriteFile("a.txt", "content\n")
	s.env.GitCommitWithHooksAsAgent("add a.txt", "a.txt")
	s.assertCheckpointWithoutTranscript(t, "a.txt")

	// The turn end rewrites the turn's checkpoints with the full transcript.
	s.hook(t, "agent_end")
	s.assertCheckpointWithoutTranscript(t, "a.txt")
}

// An empty stored copy would make a session idle for over a day look like it has
// nothing new, after the commit was already given its checkpoint trailer.
func TestPiSQLiteSession_CommitLongAfterTurn(t *testing.T) {
	t.Parallel()
	s := newPiSQLiteSession(t)
	s.turn(t, "a.txt")

	state, err := s.env.GetSessionState(piSQLiteSessionID)
	require.NoError(t, err)
	longAgo := time.Now().Add(-30 * time.Hour)
	state.LastInteractionTime = &longAgo
	require.NoError(t, s.env.WriteSessionState(piSQLiteSessionID, state))

	s.env.GitCommitWithHooks("add a.txt", "a.txt")
	s.assertCheckpointWithoutTranscript(t, "a.txt")
}

// An older CLI stored the SQLite file as the session's transcript copy.
func TestPiSQLiteSession_StoredCopyFromOlderCLI(t *testing.T) {
	t.Parallel()

	t.Run("read at commit", func(t *testing.T) {
		t.Parallel()
		s := newPiSQLiteSession(t)
		s.turn(t, "a.txt")
		require.NoError(t, os.WriteFile(s.storedCopy(), []byte(piSQLiteContent), 0o600))
		require.NoError(t, os.Remove(s.file))

		s.env.GitCommitWithHooks("add a.txt", "a.txt")
		s.assertCheckpointWithoutTranscript(t, "a.txt")
	})

	t.Run("removed at the next turn end", func(t *testing.T) {
		t.Parallel()
		s := newPiSQLiteSession(t)
		s.turn(t, "a.txt")
		require.NoError(t, os.WriteFile(s.storedCopy(), []byte(piSQLiteContent), 0o600))

		s.turn(t, "b.txt")
		require.NoFileExists(t, s.storedCopy())
	})
}
