//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// ENT-5059: a tool hosting Pi reported its SQLite database as Pi's session
// file. Its bytes must not reach a checkpoint, and the checkpoint must still be
// written for the files the session changed.

const (
	piForeignSessionID = "0198c2d4-5e6f-7a8b-9c0d-1e2f3a4b5c6d"
	piForeignMarker    = "row-content-marker"
	piForeignPrompt    = "add the feature"
)

type piForeignSession struct {
	env  *TestEnv
	file string
}

func newPiForeignSession(t *testing.T) *piForeignSession {
	t.Helper()
	file := filepath.Join(t.TempDir(), piForeignSessionID+".sqlite")
	content := "SQLite format 3\x00\x10\x00\x01\x01\x00\n\x00" + piForeignMarker + "\n\x00\xff\n"
	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	return &piForeignSession{env: NewFeatureBranchEnv(t), file: file}
}

func (s *piForeignSession) hook(t *testing.T, name string) {
	t.Helper()
	input, err := json.Marshal(map[string]string{
		"type": name, "cwd": s.env.RepoDir, "session_id": piForeignSessionID,
		"session_file": s.file, "prompt": piForeignPrompt,
	})
	require.NoError(t, err)
	out := s.env.newHookRunner().runAgentHookWithOutput("pi", name, input)
	require.NoError(t, out.Err, "%s: %s", name, out.Stderr)
}

// writePiSession replaces the session file with one in Pi's own format.
func (s *piForeignSession) writePiSession(t *testing.T) {
	t.Helper()
	require.NoError(t, os.WriteFile(s.file, []byte(strings.Join([]string{
		`{"type":"session","version":3,"id":"` + piForeignSessionID + `"}`,
		`{"type":"message","id":"m1","message":{"role":"user","content":"` + piForeignPrompt + `"}}`,
	}, "\n")+"\n"), 0o600))
}

// recordTranscriptPath makes the session state look as an older CLI left it:
// with path recorded and nothing refused.
func (s *piForeignSession) recordTranscriptPath(t *testing.T, path string) {
	t.Helper()
	state, err := s.env.GetSessionState(piForeignSessionID)
	require.NoError(t, err)
	state.TranscriptPath, state.TranscriptRefused = path, false
	require.NoError(t, s.env.WriteSessionState(piForeignSessionID, state))
}

// storeDatabaseCopy stores the database as the session's transcript copy, as
// an older CLI's turn end did, and returns the copy's repo-relative path.
func (s *piForeignSession) storeDatabaseCopy(t *testing.T) string {
	t.Helper()
	database, err := os.ReadFile(s.file)
	require.NoError(t, err)
	name := filepath.Join(paths.SessionMetadataDirFromSessionID(piForeignSessionID), paths.TranscriptFileName)
	s.env.WriteFile(name, string(database))
	return name
}

// requireCheckpointWithoutTranscript checks HEAD's checkpoint: it lists
// feature.go, keeps the prompt, and neither it nor any other git object holds
// the database's bytes.
func (s *piForeignSession) requireCheckpointWithoutTranscript(t *testing.T) {
	t.Helper()
	cpID := s.env.GetCheckpointIDFromCommitMessage(s.env.GetHeadHash())
	require.NotEmpty(t, cpID, "the commit must be linked to a checkpoint")
	v := CheckpointValidation{CheckpointID: cpID, SessionID: piForeignSessionID, FilesTouched: []string{"feature.go"}}
	s.env.validateCheckpointSummary(v)
	s.env.validateSessionMetadata(v)
	s.env.validatePromptContent(cpID, []string{piForeignPrompt})

	stored := testutil.RunGit(t, s.env.RepoDir, "ls-tree", "-r", "--name-only", paths.MetadataBranchName)
	require.NotContains(t, stored, paths.TranscriptFileName)
	history := testutil.RunGit(t, s.env.RepoDir, "log", "--all", "-p", "--text")
	require.NotContains(t, history, piForeignMarker)
	require.NotContains(t, history, "SQLite format 3")
}

func TestPiForeignSessionFile_CommitAfterTurn(t *testing.T) {
	t.Parallel()
	s := newPiForeignSession(t)

	s.hook(t, "before_agent_start")
	s.env.WriteFile("feature.go", "package main\n")
	s.hook(t, "agent_end")

	state := s.env.AssertTurnEndRecorded(piForeignSessionID, "feature.go")
	require.True(t, state.TranscriptRefused)
	require.Empty(t, state.TranscriptPath)

	s.env.GitCommitWithHooks("Add feature", "feature.go")
	s.requireCheckpointWithoutTranscript(t)
}

func TestPiForeignSessionFile_AgentCommitsMidTurn(t *testing.T) {
	t.Parallel()
	s := newPiForeignSession(t)

	s.hook(t, "before_agent_start")
	s.env.WriteFile("feature.go", "package main\n")
	s.env.GitCommitWithHooksAsAgent("Add feature", "feature.go")
	s.requireCheckpointWithoutTranscript(t)

	s.hook(t, "agent_end")
	s.requireCheckpointWithoutTranscript(t)
	state, err := s.env.GetSessionState(piForeignSessionID)
	require.NoError(t, err)
	require.Empty(t, state.TurnCheckpointIDs)
	require.Nil(t, state.CaptureDegradedAt, "no transcript is outstanding")
}

// A session an older CLI recorded keeps the database's path in its state and a
// copy of it as the stored transcript. A commit before the next hook must not
// condense either.
func TestPiForeignSessionFile_RecordedByOlderCLI(t *testing.T) {
	t.Parallel()
	for _, commit := range []string{"after turn", "mid-turn"} {
		t.Run(commit, func(t *testing.T) {
			t.Parallel()
			s := newPiForeignSession(t)
			s.hook(t, "before_agent_start")
			s.env.WriteFile("feature.go", "package main\n")
			if commit == "after turn" {
				s.hook(t, "agent_end")
			}

			s.recordTranscriptPath(t, s.file)
			storedCopy := s.storeDatabaseCopy(t)

			if commit == "after turn" {
				s.env.GitCommitWithHooks("Add feature", "feature.go")
			} else {
				s.env.GitCommitWithHooksAsAgent("Add feature", "feature.go")
			}
			s.requireCheckpointWithoutTranscript(t)

			s.hook(t, "agent_end")
			s.requireCheckpointWithoutTranscript(t)
			require.False(t, s.env.FileExists(storedCopy), "turn end removes the stored database copy")
		})
	}
}

// A turn end that names no session file refuses nothing, so finalize itself must
// not use a database path an older CLI recorded.
func TestPiForeignSessionFile_FinalizeRecordedPath(t *testing.T) {
	t.Parallel()
	s := newPiForeignSession(t)
	s.hook(t, "before_agent_start")
	s.env.WriteFile("feature.go", "package main\n")
	s.env.GitCommitWithHooksAsAgent("Add feature", "feature.go")
	s.recordTranscriptPath(t, s.file)

	s.file = ""
	s.hook(t, "agent_end")

	s.requireCheckpointWithoutTranscript(t)
	state, err := s.env.GetSessionState(piForeignSessionID)
	require.NoError(t, err)
	require.True(t, state.TranscriptRefused)
	require.Empty(t, state.TurnCheckpointIDs)
}

// With only the stored copy left to refuse, the checkpoint keeps its prompt.
func TestPiForeignSessionFile_OnlyStoredCopy(t *testing.T) {
	t.Parallel()
	s := newPiForeignSession(t)
	s.hook(t, "before_agent_start")
	s.env.WriteFile("feature.go", "package main\n")
	s.hook(t, "agent_end")
	s.recordTranscriptPath(t, "")
	s.storeDatabaseCopy(t)

	s.env.GitCommitWithHooks("Add feature", "feature.go")
	s.requireCheckpointWithoutTranscript(t)
}

// A file refused at turn start, such as one with a half-written header, can be
// a Pi session by turn end. The turn's checkpoints then get its transcript.
func TestPiForeignSessionFile_UsableByTurnEnd(t *testing.T) {
	t.Parallel()
	s := newPiForeignSession(t)
	s.file = filepath.Join(t.TempDir(), piForeignSessionID+".jsonl")
	require.NoError(t, os.WriteFile(s.file, []byte(`{"type":"sess`), 0o600))

	s.hook(t, "before_agent_start")
	s.env.WriteFile("feature.go", "package main\n")
	s.env.GitCommitWithHooksAsAgent("Add feature", "feature.go")
	s.requireCheckpointWithoutTranscript(t)

	s.writePiSession(t)
	s.hook(t, "agent_end")

	state, err := s.env.GetSessionState(piForeignSessionID)
	require.NoError(t, err)
	require.False(t, state.TranscriptRefused)
	require.NotEmpty(t, state.TranscriptPath)
	cpID := s.env.GetCheckpointIDFromCommitMessage(s.env.GetHeadHash())
	s.env.validateTranscriptJSONL(cpID, []string{piForeignPrompt})
}

// Pi creates its own session file lazily; the refusal must not catch that.
func TestPiSessionFile_CreatedDuringTurn(t *testing.T) {
	t.Parallel()
	s := newPiForeignSession(t)
	s.file = filepath.Join(t.TempDir(), "2026-12-28T00-00-00-000Z_"+piForeignSessionID+".jsonl")

	s.hook(t, "before_agent_start")
	state, err := s.env.GetSessionState(piForeignSessionID)
	require.NoError(t, err)
	require.Equal(t, s.file, state.TranscriptPath)
	require.False(t, state.TranscriptRefused)

	s.env.WriteFile("feature.go", "package main\n")
	s.writePiSession(t)
	s.hook(t, "agent_end")
	s.env.GitCommitWithHooks("Add feature", "feature.go")

	cpID := s.env.GetCheckpointIDFromCommitMessage(s.env.GetHeadHash())
	require.NotEmpty(t, cpID)
	s.env.validateTranscriptJSONL(cpID, []string{piForeignPrompt})
}
