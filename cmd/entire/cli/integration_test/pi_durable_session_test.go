//go:build integration

package integration

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/transcript/pidurable/pidurabletest"
)

// A tool hosting Pi on @earendil-works/pi-durable names the session's SQLite
// database as Pi's session file. The checkpoint stores the root
// conversation converted to Pi JSONL, never the database.

func newPiDurableSession(t *testing.T) *piForeignSession {
	t.Helper()
	file := filepath.Join(t.TempDir(), piForeignSessionID+".sqlite")
	pidurabletest.WriteSession(t, file, "wal")
	return &piForeignSession{env: NewFeatureBranchEnv(t), file: file}
}

// checkpointTranscript returns the transcript stored in HEAD's checkpoint.
func (s *piForeignSession) checkpointTranscript(t *testing.T) string {
	t.Helper()
	cpID := s.env.GetCheckpointIDFromCommitMessage(s.env.GetHeadHash())
	require.NotEmpty(t, cpID, "the commit must be linked to a checkpoint")
	content, found := s.env.ReadFileFromBranch(paths.MetadataBranchName, SessionFilePath(cpID, paths.TranscriptFileName))
	require.True(t, found, "the checkpoint must hold a transcript")
	return content
}

// requireNoDatabaseInHistory checks that no git object holds the database or
// a conversation other than the root.
func (s *piForeignSession) requireNoDatabaseInHistory(t *testing.T) {
	t.Helper()
	history := testutil.RunGit(t, s.env.RepoDir, "log", "--all", "-p", "--text")
	require.NotContains(t, history, "SQLite format 3")
	require.NotContains(t, history, pidurabletest.SidePrompt)
	require.NotContains(t, history, pidurabletest.ForkedPrompt)
}

func TestPiDurableSession_CommitAfterTurn(t *testing.T) {
	t.Parallel()
	s := newPiDurableSession(t)

	s.hook(t, "before_agent_start")
	s.env.WriteFile("feature.go", "package main\n")
	s.hook(t, "agent_end")

	state := s.env.AssertTurnEndRecorded(piForeignSessionID, "feature.go")
	require.False(t, state.TranscriptRefused)
	require.NotEqual(t, s.file, state.TranscriptPath, "the state names the conversion, not the database")

	s.env.GitCommitWithHooks("Add feature", "feature.go")
	cpID := s.env.GetCheckpointIDFromCommitMessage(s.env.GetHeadHash())
	s.env.validateTranscriptJSONL(cpID, []string{pidurabletest.FirstPrompt, pidurabletest.LastPrompt})
	s.requireNoDatabaseInHistory(t)
}

// An agent commit mid-turn is condensed from the conversion made at turn
// start; turn end's finalize rewrites that checkpoint with the whole turn.
func TestPiDurableSession_AgentCommitsMidTurn(t *testing.T) {
	t.Parallel()
	s := newPiDurableSession(t)

	s.hook(t, "before_agent_start")
	pidurabletest.AppendEntry(t, s.file, 40, "pi.user",
		`{"role":"user","content":[{"type":"text","text":"MID TURN PROMPT"}],"timestamp":1798268500000}`)
	s.env.WriteFile("feature.go", "package main\n")
	s.env.GitCommitWithHooksAsAgent("Add feature", "feature.go")

	midTurn := s.checkpointTranscript(t)
	require.Contains(t, midTurn, pidurabletest.LastPrompt)
	require.NotContains(t, midTurn, "MID TURN PROMPT", "written after the turn-start conversion")

	pidurabletest.AppendEntry(t, s.file, 41, "pi.assistant",
		`{"role":"assistant","content":[{"type":"text","text":"MID TURN REPLY"}],"api":"anthropic-messages","provider":"anthropic","model":"claude-sonnet-5-5","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0},"stopReason":"stop","timestamp":1798268501000}`)
	s.hook(t, "agent_end")

	finalized := s.checkpointTranscript(t)
	require.Contains(t, finalized, "MID TURN PROMPT")
	require.Contains(t, finalized, "MID TURN REPLY")
	s.requireNoDatabaseInHistory(t)
}
