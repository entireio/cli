//go:build integration

package integration

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

func TestSHA256Repository_EnableAndFirstCheckpoint(t *testing.T) {
	t.Parallel()
	requireGitSHA256Support(t)

	env := NewTestEnv(t)

	// Set up the SHA-256 repo and initial commit directly via git CLI rather
	// than going through `entire enable --init-repo`. Integration tests
	// deliberately avoid the bootstrap path and invoke hooks via
	// getTestBinary() instead, so they exercise the same binary under test.
	gitOutput(t, "", "init", "--object-format=sha256", env.RepoDir)
	gitOutput(t, env.RepoDir, "config", "user.name", "Test User")
	gitOutput(t, env.RepoDir, "config", "user.email", "test@example.com")
	gitOutput(t, env.RepoDir, "config", "commit.gpgsign", "false")
	env.WriteFile("README.md", "# SHA-256 repo\n")
	gitOutput(t, env.RepoDir, "add", "README.md")
	gitOutput(t, env.RepoDir, "commit", "-m", "Initial SHA-256 commit")

	// Pin the git-branch backend: this test asserts the v1-branch condensation
	// flow in a SHA-256 repo, and first-run enable now defaults new setups to
	// git-refs.
	output := env.RunCLI(
		"enable",
		"--agent", agentClaudeCode,
		"--telemetry=false",
		"--checkpoint-backend", "branch",
	)
	if !strings.Contains(output, paths.MetadataBranchName) {
		t.Fatalf("expected enable to create %s branch, got output:\n%s", paths.MetadataBranchName, output)
	}

	if got := gitOutput(t, env.RepoDir, "rev-parse", "--show-object-format=storage"); got != "sha256" {
		t.Fatalf("repository object format = %q, want sha256", got)
	}

	initialHead := gitOutput(t, env.RepoDir, "rev-parse", "HEAD")
	requireHexLen(t, "initial HEAD", initialHead)
	initialMetadataHead := gitOutput(t, env.RepoDir, "rev-parse", paths.MetadataBranchName)
	requireHexLen(t, "initial metadata branch HEAD", initialMetadataHead)

	sess := env.NewSession()
	prompt := "Create a file in the SHA-256 repo"
	if err := env.SimulateUserPromptSubmitWithPromptAndTranscriptPath(sess.ID, prompt, sess.TranscriptPath); err != nil {
		t.Fatalf("user-prompt-submit failed: %v", err)
	}

	const mainContent = "package main\n\nfunc main() {}\n"
	env.WriteFile("main.go", mainContent)
	sess.CreateTranscript(prompt, []FileChange{{Path: "main.go", Content: mainContent}})
	if err := env.SimulateStop(sess.ID, sess.TranscriptPath); err != nil {
		t.Fatalf("stop hook failed creating first checkpoint: %v", err)
	}

	state, err := env.GetSessionState(sess.ID)
	if err != nil {
		t.Fatalf("GetSessionState failed: %v", err)
	}
	if state == nil || state.StepCount != 1 {
		t.Fatalf("session StepCount after first checkpoint = %#v, want 1", state)
	}

	// The recorded turn-end content hash is in the repository's object format.
	recorded := env.AssertTurnEndRecorded(sess.ID, "main.go")
	requireHexLen(t, "recorded file hash", recorded.TouchedFileHashes["main.go"])

	env.GitCommitWithHooks("Add SHA-256 main", "main.go")
	userHead := gitOutput(t, env.RepoDir, "rev-parse", "HEAD")
	requireHexLen(t, "user commit", userHead)
	if userHead == initialHead {
		t.Fatal("expected user commit to advance HEAD")
	}

	metadataHead := gitOutput(t, env.RepoDir, "rev-parse", paths.MetadataBranchName)
	requireHexLen(t, "checkpoint metadata commit", metadataHead)
	if metadataHead == initialMetadataHead {
		t.Fatal("expected metadata branch to advance after condensing the first checkpoint")
	}

	subject := gitOutput(t, env.RepoDir, "log", "-1", "--format=%s", paths.MetadataBranchName)
	if !strings.HasPrefix(subject, "Checkpoint: ") {
		t.Fatalf("metadata branch latest subject = %q, want Checkpoint: <id>", subject)
	}
	checkpointID := strings.TrimPrefix(subject, "Checkpoint: ")
	if len(checkpointID) != 12 {
		t.Fatalf("checkpoint ID length = %d, want 12: %q", len(checkpointID), checkpointID)
	}
	if _, found := env.ReadFileFromBranch(paths.MetadataBranchName, SessionMetadataPath(checkpointID)); !found {
		t.Fatalf("expected session metadata for checkpoint %s on %s", checkpointID, paths.MetadataBranchName)
	}
}

// TestSHA256Repository_CheckpointPushToRemote covers both checkpoint backends
// in a SHA-256 repository end to end: a checkpoint condensed at commit is
// pushed by the pre-push hook to a SHA-256 remote and lands there under
// SHA-256 object IDs.
func TestSHA256Repository_CheckpointPushToRemote(t *testing.T) {
	t.Parallel()
	requireGitSHA256Support(t)
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewTestEnv(t)
		env.CheckpointStore = backend
		gitOutput(t, "", "init", "--object-format=sha256", "-b", "main", env.RepoDir)
		gitOutput(t, env.RepoDir, "config", "user.name", testAuthorName)
		gitOutput(t, env.RepoDir, "config", "user.email", testAuthorEmail)
		gitOutput(t, env.RepoDir, "config", "commit.gpgsign", "false")
		gitOutput(t, env.RepoDir, "config", "core.hooksPath", filepath.Join(env.RepoDir, ".git", "hooks"))
		env.setGitConfigBaseline()
		env.InitEntire()
		env.WriteFile(".gitignore", ".entire/\n")
		env.WriteFile("README.md", "# SHA-256 repo\n")
		env.GitAdd(".gitignore")
		env.GitAdd("README.md")
		env.GitCommit("Initial commit")
		env.GitCheckoutNewBranch("feature/sha256")

		bare := t.TempDir()
		gitOutput(t, bare, "init", "--bare", "--object-format=sha256")
		gitOutput(t, env.RepoDir, "remote", "add", "origin", bare)
		env.setGitConfigBaseline()
		env.GitPush("origin", "HEAD")

		checkpointID := createCheckpointedCommit(t, env, "Add a", "a.go", "package a\n", "Add a")
		if checkpointID == "" {
			t.Fatal("no checkpoint ID after condensation")
		}

		env.RunPrePush("origin")
		if !env.CheckpointExistsOnRemote(bare, checkpointID) {
			t.Fatalf("checkpoint %s was not pushed to the SHA-256 remote", checkpointID)
		}

		refs := gitOutput(t, bare, "for-each-ref", "--format=%(objectname) %(refname)")
		var checkpointRefs int
		for line := range strings.Lines(refs) {
			oid, ref, _ := strings.Cut(strings.TrimSpace(line), " ")
			requireHexLen(t, "remote "+ref, oid)
			if strings.Contains(ref, "entire/checkpoints") {
				checkpointRefs++
			}
		}
		if checkpointRefs == 0 {
			t.Fatalf("remote has no checkpoint refs:\n%s", refs)
		}
	})
}

func requireGitSHA256Support(t *testing.T) {
	t.Helper()

	dir := t.TempDir()
	cmd := exec.Command("git", "init", "--object-format=sha256", dir) //nolint:noctx // test capability probe
	cmd.Env = testutil.GitIsolatedEnv()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("git does not support SHA-256 repositories: %v\n%s", err, output)
	}
	if got := gitOutput(t, dir, "rev-parse", "--show-object-format=storage"); got != "sha256" {
		t.Skipf("git initialized object format %q, not sha256", got)
	}
}

// gitOutput runs `git <args...>` and returns trimmed combined output. An empty
// dir leaves cmd.Dir unset, which is appropriate for commands that take a path
// argument (e.g. `git init <dir>`).
func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()

	return strings.TrimSpace(testutil.RunGit(t, dir, args...))
}

const sha256HexLen = 64

func requireHexLen(t *testing.T, label, value string) {
	t.Helper()

	if len(value) != sha256HexLen {
		t.Fatalf("%s length = %d, want %d: %q", label, len(value), sha256HexLen, value)
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			t.Fatalf("%s contains non-hex character %q: %q", label, r, value)
		}
	}
}
