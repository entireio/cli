//go:build integration

package integration

import (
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
