//go:build integration

package integration

import (
	"encoding/json"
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
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewTestEnv(t)
		env.CheckpointStore = backend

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

		output := env.RunCLI(
			"enable",
			"--agent", agentClaudeCode,
			"--telemetry=false",
			"--checkpoint-backend", backend,
		)

		if got := gitOutput(t, env.RepoDir, "rev-parse", "--show-object-format=storage"); got != "sha256" {
			t.Fatalf("repository object format = %q, want sha256", got)
		}

		var initialMetadataHead string
		if backend == StoreGitBranch {
			if !strings.Contains(output, paths.MetadataBranchName) {
				t.Fatalf("expected enable to create %s branch, got output:\n%s", paths.MetadataBranchName, output)
			}
			initialMetadataHead = gitOutput(t, env.RepoDir, "rev-parse", paths.MetadataBranchName)
			requireHexLen(t, "initial metadata branch HEAD", initialMetadataHead)
		}

		initialHead := gitOutput(t, env.RepoDir, "rev-parse", "HEAD")
		requireHexLen(t, "initial HEAD", initialHead)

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

		checkpointID := env.LatestCheckpointID()
		if checkpointID == "" {
			t.Fatal("no checkpoint ID after the commit")
		}

		if backend == StoreGitRefs {
			ref := checkpointRefName(checkpointID)
			requireHexLen(t, "checkpoint ref "+ref, gitOutput(t, env.RepoDir, "rev-parse", ref))
			tree := gitOutput(t, env.RepoDir, "ls-tree", "-r", "--format=%(objectname)", ref)
			if tree == "" {
				t.Fatalf("checkpoint ref %s holds an empty tree", ref)
			}
			for line := range strings.Lines(tree) {
				requireHexLen(t, "blob in "+ref, strings.TrimSpace(line))
			}
			return
		}

		metadataHead := gitOutput(t, env.RepoDir, "rev-parse", paths.MetadataBranchName)
		requireHexLen(t, "checkpoint metadata commit", metadataHead)
		if metadataHead == initialMetadataHead {
			t.Fatal("expected metadata branch to advance after condensing the first checkpoint")
		}
		subject := gitOutput(t, env.RepoDir, "log", "-1", "--format=%s", paths.MetadataBranchName)
		if subject != "Checkpoint: "+checkpointID {
			t.Fatalf("metadata branch latest subject = %q, want Checkpoint: %s", subject, checkpointID)
		}
		if _, found := env.ReadFileFromBranch(paths.MetadataBranchName, SessionMetadataPath(checkpointID)); !found {
			t.Fatalf("expected session metadata for checkpoint %s on %s", checkpointID, paths.MetadataBranchName)
		}
	})
}

// TestSHA256Repository_CheckpointPushToRemote covers both checkpoint backends
// in a SHA-256 repository end to end: a checkpoint condensed at commit is
// pushed by the pre-push hook to a SHA-256 remote and lands there under
// SHA-256 object IDs.
func TestSHA256Repository_CheckpointPushToRemote(t *testing.T) {
	t.Parallel()
	requireGitSHA256Support(t)
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := newSHA256FeatureEnv(t, backend)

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

// TestSHA256Repository_CheckpointRemoteInSHA1 covers a SHA-256 repository whose
// GitHub checkpoint_remote is a SHA-1 repository. Git cannot push between the
// two. Setup asks the destination and refuses it. A push that meets it anyway
// reports the mismatch once and stays fail-soft. When the destination becomes
// a SHA-256 repository, setup accepts it and the queued checkpoints go out.
func TestSHA256Repository_CheckpointRemoteInSHA1(t *testing.T) {
	t.Parallel()
	requireGitSHA256Support(t)
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := newSHA256FeatureEnv(t, backend)

		// The URLs github:org/checkpoints derives are redirected at local
		// bares, so setup and push ask a real repository without the network.
		origin := t.TempDir()
		gitOutput(t, origin, "init", "--bare", "--object-format=sha256")
		gitOutput(t, env.RepoDir, "remote", "add", "origin", "file://"+origin)
		sha1Checkpoints := t.TempDir()
		gitOutput(t, sha1Checkpoints, "init", "--bare", "--object-format=sha1")
		redirectGitHubCheckpointRemote(t, env, sha1Checkpoints)
		env.setGitConfigBaseline()

		const wantMismatch = "uses sha1 and this repository uses sha256, so git cannot push between them"
		out, err := env.RunCLIWithError("configure", "--local", "--checkpoint-remote", "github:"+checkpointRemoteRepoSlug)
		if err == nil || !strings.Contains(out, "checkpoint remote github:"+checkpointRemoteRepoSlug+" "+wantMismatch) {
			t.Fatalf("configure accepted a SHA-1 checkpoint remote for a SHA-256 repository (err %v):\n%s", err, out)
		}

		// The same destination, written into settings by hand, as an older CLI
		// or a teammate's committed settings would leave it.
		setCheckpointRemote(t, env, paths.SettingsFileName, "github", checkpointRemoteRepoSlug)
		setCheckpointRemote(t, env, "settings.local.json", "github", checkpointRemoteRepoSlug)
		env.GitPush("origin", "HEAD")

		if createCheckpointedCommit(t, env, "Add a", "a.go", "package a\n", "Add a") == "" {
			t.Fatal("no checkpoint ID after condensation")
		}

		first := env.RunPrePushOutput("origin")
		if !strings.Contains(first, wantMismatch) {
			t.Fatalf("the first push did not report the format mismatch:\n%s", first)
		}
		second := env.RunPrePushOutput("origin")
		if strings.Contains(second, wantMismatch) {
			t.Fatalf("a later push reported the mismatch again:\n%s", second)
		}
		if env.CheckpointsPresentOnRemote(sha1Checkpoints) {
			t.Fatal("a checkpoint reached a SHA-1 remote")
		}

		sha256Checkpoints := t.TempDir()
		gitOutput(t, sha256Checkpoints, "init", "--bare", "--object-format=sha256")
		gitOutput(t, env.RepoDir, "config", "--remove-section", "url.file://"+sha1Checkpoints)
		redirectGitHubCheckpointRemote(t, env, sha256Checkpoints)
		env.setGitConfigBaseline()
		env.RunCLI("configure", "--local", "--checkpoint-remote", "github:"+checkpointRemoteRepoSlug)

		env.RunPrePushOutput("origin")
		if !env.CheckpointsPresentOnRemote(sha256Checkpoints) {
			t.Fatal("the queued checkpoints did not reach the SHA-256 checkpoint remote")
		}
	})
}

// TestSHA256Repository_ReadCheckpointFromSHA1Remote covers a SHA-256 clone
// that reads a checkpoint a SHA-1 clone pushed. Git cannot fetch between the
// two, so the read fails. The error names both formats, not git's own text.
func TestSHA256Repository_ReadCheckpointFromSHA1Remote(t *testing.T) {
	t.Parallel()
	requireGitSHA256Support(t)
	ForEachBackend(t, func(t *testing.T, backend string) {
		writer := NewFeatureBranchEnv(t)
		writer.CheckpointStore = backend
		sha1Remote := writer.SetupBareRemote()
		checkpointID := createCheckpointedCommit(t, writer, "Add a", "a.go", "package a\n", "Add a")
		writer.RunPrePush("origin")
		if !writer.CheckpointExistsOnRemote(sha1Remote, checkpointID) {
			t.Fatalf("checkpoint %s did not reach the SHA-1 remote", checkpointID)
		}

		env := newSHA256FeatureEnv(t, backend)
		origin := t.TempDir()
		gitOutput(t, origin, "init", "--bare", "--object-format=sha256")
		gitOutput(t, env.RepoDir, "remote", "add", "origin", "file://"+origin)
		gitOutput(t, env.RepoDir, "remote", "add", "upstream", "file://"+sha1Remote)
		env.setGitConfigBaseline()
		env.PatchSettings(map[string]any{
			"strategy_options": map[string]any{"checkpoint_push_remote": "upstream"},
		})

		out, err := env.RunCLIWithError("checkpoint", "explain", "--checkpoint", checkpointID)
		if err == nil {
			t.Fatalf("explain read a checkpoint across object formats:\n%s", out)
		}
		if !strings.Contains(out, "uses sha1 and this repository uses sha256, so git cannot fetch between them") {
			t.Errorf("explain did not name the format mismatch:\n%s", out)
		}
		if strings.Contains(out, "mismatched algorithms") {
			t.Errorf("explain printed git's raw error:\n%s", out)
		}
	})
}

// TestSHA256Repository_DeleteCheckpoint deletes a checkpoint in a SHA-256
// repository, locally and on its SHA-256 remote. The local delete goes
// through a compare-and-swap whose zero id must be SHA-256 wide.
func TestSHA256Repository_DeleteCheckpoint(t *testing.T) {
	t.Parallel()
	requireGitSHA256Support(t)
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := newSHA256FeatureEnv(t, backend)
		bare := t.TempDir()
		gitOutput(t, bare, "init", "--bare", "--object-format=sha256")
		gitOutput(t, env.RepoDir, "remote", "add", "origin", bare)
		env.setGitConfigBaseline()
		env.GitPush("origin", "HEAD")

		checkpointID := createCheckpointedCommit(t, env, "Add a", "a.go", "package a\n", "Add a")
		env.RunPrePush("origin")
		if !env.CheckpointExistsOnRemote(bare, checkpointID) {
			t.Fatalf("fixture: checkpoint %s was not pushed", checkpointID)
		}

		var plan struct {
			SessionStates []struct {
				SessionID string `json:"session_id"`
			} `json:"session_states"`
		}
		if err := json.Unmarshal([]byte(env.RunCLI("checkpoint", "delete", checkpointID, "--dry-run", "--json")), &plan); err != nil {
			t.Fatalf("parse the delete plan: %v", err)
		}
		for _, state := range plan.SessionStates {
			if err := env.SimulateSessionEnd(state.SessionID); err != nil {
				t.Fatalf("end session %s: %v", state.SessionID, err)
			}
		}

		out := env.RunCLI("checkpoint", "delete", checkpointID, "--force")
		if !strings.Contains(out, "Deleted checkpoint "+checkpointID) {
			t.Fatalf("delete did not report success:\n%s", out)
		}
		if env.checkpointExistsLocally(checkpointID) {
			t.Error("the local copy is still there")
		}
		if env.CheckpointExistsOnRemote(bare, checkpointID) {
			t.Error("the remote copy is still there")
		}
	})
}

func TestSHA256Repository_MigrateCheckpointsToRefs(t *testing.T) {
	t.Parallel()
	requireGitSHA256Support(t)
	env := newSHA256FeatureEnv(t, StoreGitBranch)
	checkpointID := createCheckpointedCommit(t, env, "Add a", "a.go", "package a\n", "Add a")

	env.RunCLI("doctor", "migrate-checkpoints")

	ref := strings.TrimSpace(testutil.RunGit(t, env.RepoDir, "for-each-ref", "--format=%(refname) %(objectname)", checkpointRefPrefix+"*/"+checkpointID))
	name, id, ok := strings.Cut(ref, " ")
	if !ok || len(id) != 64 {
		t.Fatalf("migration did not write a SHA-256 checkpoint ref for %s: %q", checkpointID, ref)
	}
	testutil.RunGit(t, env.RepoDir, "fsck", "--no-dangling", "--connectivity-only", name)

	env.CheckpointStore = StoreGitRefs
	if out, err := env.RunCLIWithError("checkpoint", "explain", "--checkpoint", checkpointID); err != nil {
		t.Fatalf("explain after migration: %v\n%s", err, out)
	}
}

// newSHA256FeatureEnv is a SHA-256 repository with Entire initialized on the
// given backend, one commit on main, and feature/sha256 checked out.
func newSHA256FeatureEnv(t *testing.T, backend string) *TestEnv {
	t.Helper()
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
	return env
}

// redirectGitHubCheckpointRemote points both URLs that github:org/checkpoints
// can derive at bare.
func redirectGitHubCheckpointRemote(t *testing.T, env *TestEnv, bare string) {
	t.Helper()
	for _, derived := range []string{
		"https://github.com/" + checkpointRemoteRepoSlug + ".git",
		"git@github.com:" + checkpointRemoteRepoSlug + ".git",
	} {
		gitOutput(t, env.RepoDir, "config", "--add", "url.file://"+bare+".insteadOf", derived)
	}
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
