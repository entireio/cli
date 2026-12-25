//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestManualCommit_SessionStateOmitsUntrackedFiles tests that session state does
// not record the worktree's untracked files. Every hook decodes every session's
// state, so a per-session copy of a large untracked tree made each hook cost
// (untracked files) x (sessions) in memory and time, and nothing read the list.
func TestManualCommit_SessionStateOmitsUntrackedFiles(t *testing.T) {
	t.Parallel()
	env := NewTestEnv(t)
	defer env.Cleanup()

	env.InitRepo()

	env.WriteFile(".gitignore", "node_modules/\n")
	env.WriteFile("README.md", "# Test Repository")
	env.GitAdd(".gitignore", "README.md")
	env.GitCommit("Initial commit with .gitignore")

	env.GitCheckoutNewBranch("feature/untracked-test")

	// Untracked files present before the session starts, ignored and not.
	env.WriteFile("node_modules/express/index.js", "module.exports = {}")
	env.WriteFile("config.local.json", `{"key": "value"}`)
	env.WriteFile("notes.txt", "my notes")

	env.InitEntire()

	session := env.NewSession()
	if err := env.SimulateUserPromptSubmit(session.ID); err != nil {
		t.Fatalf("SimulateUserPromptSubmit failed: %v", err)
	}

	// Create a checkpoint so session state is persisted
	env.WriteFile("app.go", "package main")
	session.CreateTranscript(
		"Create app",
		[]FileChange{{Path: "app.go", Content: "package main"}},
	)
	if err := env.SimulateStop(session.ID, session.TranscriptPath); err != nil {
		t.Fatalf("SimulateStop failed: %v", err)
	}

	sessionStateDir := filepath.Join(env.RepoDir, ".git", "entire-sessions")
	stateFiles, err := os.ReadDir(sessionStateDir)
	if err != nil {
		t.Fatalf("Failed to read session state dir: %v", err)
	}
	if len(stateFiles) == 0 {
		t.Fatal("Expected session state file")
	}

	stateFile := filepath.Join(sessionStateDir, stateFiles[0].Name())
	stateData, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("Failed to read session state file: %v", err)
	}
	stateContent := string(stateData)

	if strings.Contains(stateContent, "untracked_files_at_start") {
		t.Errorf("session state should not record untracked_files_at_start, got:\n%s", stateContent)
	}
	for _, name := range []string{"node_modules", "config.local.json", "notes.txt"} {
		if strings.Contains(stateContent, name) {
			t.Errorf("session state should not mention pre-existing untracked file %q, got:\n%s", name, stateContent)
		}
	}
}
