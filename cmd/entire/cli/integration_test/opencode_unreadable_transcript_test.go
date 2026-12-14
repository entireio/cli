//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
)

// An OpenCode whose transcript can never be exported (for example, the
// `opencode` binary is not on the hook's PATH) must not leave commits whose
// Entire-Checkpoint trailer names a checkpoint that is never written.
// The mock export file is never written here, so every export fails as it
// does when the binary is missing.
func TestOpenCodeUnreadableTranscript_CommitsKeepTheirCheckpoints(t *testing.T) {
	t.Parallel()

	t.Run("mid-turn commit", func(t *testing.T) {
		t.Parallel()
		env := NewFeatureBranchEnv(t)
		env.InitEntireWithAgent(agent.AgentNameOpenCode)
		session := env.NewOpenCodeSession()
		if err := env.SimulateOpenCodeSessionStart(session.ID, ""); err != nil {
			t.Fatal(err)
		}
		if err := env.SimulateOpenCodeTurnStart(session.ID, "", "Add a script and commit it"); err != nil {
			t.Fatal(err)
		}
		env.WriteFile("script.sh", "#!/bin/sh\necho hello\n")
		env.GitAdd("script.sh")
		gitCommitWithHooksAsAgentCLI(t, env, "Add script", "message")
		assertTrailerCheckpointWritten(t, env, "script.sh", true)
	})

	t.Run("soft-reset squash gets no whole-commit credit", func(t *testing.T) {
		t.Parallel()
		env := NewFeatureBranchEnv(t)
		env.InitEntireWithAgent(agent.AgentNameOpenCode)
		session := env.NewOpenCodeSession()
		if err := env.SimulateOpenCodeSessionStart(session.ID, ""); err != nil {
			t.Fatal(err)
		}
		if err := env.SimulateOpenCodeTurnStart(session.ID, "", "Squash the last commit"); err != nil {
			t.Fatal(err)
		}
		env.WriteFile("script.sh", "#!/bin/sh\necho hello\n")
		env.GitAdd("script.sh")
		gitCommitWithHooksAsAgentCLI(t, env, "Add script", "message")
		testutil.RunGit(t, env.RepoDir, "reset", "-q", "--soft", "HEAD~1")
		env.WriteFile("other.sh", "#!/bin/sh\necho other\n")
		env.GitAdd("other.sh")
		gitCommitWithHooksAsAgentCLI(t, env, "Squashed", "message")
		// The squash carries the dropped commit's work, so the stamped
		// session's checkpoint is written without crediting its files.
		assertTrailerCheckpointWritten(t, env, "script.sh", false)
	})

	t.Run("commit after a failed turn end", func(t *testing.T) {
		t.Parallel()
		env := NewFeatureBranchEnv(t)
		env.InitEntireWithAgent(agent.AgentNameOpenCode)
		session := env.NewOpenCodeSession()
		if err := env.SimulateOpenCodeSessionStart(session.ID, ""); err != nil {
			t.Fatal(err)
		}
		if err := env.SimulateOpenCodeTurnStart(session.ID, "", "Add a script"); err != nil {
			t.Fatal(err)
		}
		env.WriteFile("script.sh", "#!/bin/sh\necho hello\n")
		// The turn end cannot export the transcript; its error is the bug's
		// precondition, not the assertion.
		_ = env.SimulateOpenCodeTurnEnd(session.ID, "") //nolint:errcheck // expected to fail
		env.GitAdd("script.sh")
		gitCommitWithHooksAsAgentCLI(t, env, "Add script", "message")
		assertTrailerCheckpointWritten(t, env, "script.sh", true)
	})
}

// A stamped commit whose transcript could not be read stores none of it, so
// the session's checkpoint window must stay where the previous checkpoint left
// it: the next readable commit then stores what the unreadable one could not,
// without restarting at 0 and re-covering the earlier checkpoint.
func TestOpenCodeUnreadableTranscript_WindowSurvivesUnreadableCommit(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	env.InitEntireWithAgent(agent.AgentNameOpenCode)
	session := env.NewOpenCodeSession()
	if err := env.SimulateOpenCodeSessionStart(session.ID, session.TranscriptPath); err != nil {
		t.Fatal(err)
	}

	// Turn 1: readable transcript, committed into the first checkpoint.
	const firstPrompt = "Add the first script"
	if err := env.SimulateOpenCodeTurnStart(session.ID, session.TranscriptPath, firstPrompt); err != nil {
		t.Fatal(err)
	}
	session.CreateOpenCodeTranscript(firstPrompt, []FileChange{{Path: "first.sh"}})
	setMockExport(t, env, session)
	env.WriteFile("first.sh", "#!/bin/sh\necho first\n")
	env.GitAdd("first.sh")
	gitCommitWithHooksAsAgentCLI(t, env, "Add first", "message")
	state, err := env.GetSessionState(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	windowStart := state.CheckpointTranscriptStart
	if windowStart == 0 {
		t.Fatal("readable commit did not advance the checkpoint window")
	}

	// Turn 2: the export now fails, so the stamped commit stores no transcript.
	const secondPrompt = "Add the second script"
	if err := env.SimulateOpenCodeTurnStart(session.ID, session.TranscriptPath, secondPrompt); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(mockExportPath(env, session)); err != nil {
		t.Fatal(err)
	}
	env.WriteFile("second.sh", "#!/bin/sh\necho second\n")
	env.GitAdd("second.sh")
	gitCommitWithHooksAsAgentCLI(t, env, "Add second", "message")
	assertTrailerCheckpointWritten(t, env, "second.sh", true)
	state, err = env.GetSessionState(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state.CheckpointTranscriptStart != windowStart {
		t.Fatalf("unreadable commit moved the window: start = %d, want %d", state.CheckpointTranscriptStart, windowStart)
	}

	// The transcript is readable again; the next commit stores turn 2, which
	// the unreadable commit could not, and not turn 1 again.
	session.CreateOpenCodeTranscript(secondPrompt, []FileChange{{Path: "second.sh"}, {Path: "third.sh"}})
	setMockExport(t, env, session)
	env.WriteFile("third.sh", "#!/bin/sh\necho third\n")
	env.GitAdd("third.sh")
	gitCommitWithHooksAsAgentCLI(t, env, "Add third", "message")
	ids := trailers.ParseAllCheckpoints(env.GetCommitMessage(env.GetHeadHash()))
	if len(ids) == 0 {
		t.Fatal("third commit was not stamped")
	}
	checkpointID := ids[len(ids)-1].String()
	prompts, ok := checkpointBlob(env, checkpointID, "0/"+paths.PromptFileName)
	if !ok {
		t.Fatalf("checkpoint %s has no prompts", checkpointID)
	}
	if !strings.Contains(prompts, secondPrompt) {
		t.Errorf("checkpoint %s lacks the turn the unreadable commit missed: %q", checkpointID, prompts)
	}
	if strings.Contains(prompts, firstPrompt) {
		t.Errorf("checkpoint %s re-covers the earlier checkpoint's turn: %q", checkpointID, prompts)
	}
}

// mockExportPath is where the mocked `opencode export` reads the session.
func mockExportPath(env *TestEnv, session *OpenCodeSession) string {
	return filepath.Join(env.RepoDir, ".entire", "tmp", session.ID+".json")
}

// setMockExport makes the session's current transcript what export returns.
func setMockExport(t *testing.T, env *TestEnv, session *OpenCodeSession) {
	t.Helper()
	data, err := os.ReadFile(session.TranscriptPath)
	if err != nil {
		t.Fatal(err)
	}
	dest := mockExportPath(env, session)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// assertTrailerCheckpointWritten checks HEAD's trailer names a written
// checkpoint whose session metadata does (credited) or does not list file.
func assertTrailerCheckpointWritten(t *testing.T, env *TestEnv, file string, credited bool) {
	t.Helper()
	// The fast path appends its stamp after any inherited trailers.
	ids := trailers.ParseAllCheckpoints(env.GetCommitMessage(env.GetHeadHash()))
	if len(ids) == 0 {
		// The agent's own commit always takes the fast path, which stamps it;
		// a missing trailer means the wiring under test never ran.
		t.Fatal("agent commit was not stamped with an Entire-Checkpoint trailer")
	}
	checkpointID := ids[len(ids)-1].String()
	if _, ok := checkpointBlob(env, checkpointID, paths.MetadataFileName); !ok {
		t.Fatalf("commit trailer names checkpoint %s, which was never written", checkpointID)
	}
	metadata, ok := checkpointBlob(env, checkpointID, "0/"+paths.MetadataFileName)
	if !ok {
		t.Fatalf("checkpoint %s has no session metadata", checkpointID)
	}
	if strings.Contains(metadata, file) != credited {
		t.Fatalf("checkpoint %s: %s credited = %v, want %v: %s", checkpointID, file, !credited, credited, metadata)
	}
}
