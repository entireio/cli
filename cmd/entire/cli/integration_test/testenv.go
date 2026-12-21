//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/trailers"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// Fixture git identity used by every repo this harness initializes.
const (
	testAuthorName  = "Test User"
	testAuthorEmail = "test@example.com"
)

// Values from the agent transcript JSONL wire formats the harness synthesizes.
const (
	entryTypeMessage    = "message"
	roleUser            = "user"
	roleAssistant       = "assistant"
	blockTypeText       = "text"
	blockTypeToolUse    = "tool_use"
	blockTypeToolResult = "tool_result"
)

// testBinaryPath holds the path to the CLI binary built once in TestMain.
// All tests share this binary to avoid repeated builds.
var testBinaryPath string

// getTestBinary returns the path to the shared test binary.
// It panics if TestMain hasn't run (testBinaryPath is empty).
func getTestBinary() string {
	if testBinaryPath == "" {
		panic("testBinaryPath not set - TestMain must run before tests")
	}
	return testBinaryPath
}

// TestEnv manages an isolated test environment for integration tests.
type TestEnv struct {
	T                  *testing.T
	RepoDir            string
	ClaudeProjectDir   string
	OpenCodeProjectDir string
	SessionCounter     int
	gitConfigSnapshot  string
	gitConfigGuardSet  bool

	// ExtraEnv holds additional environment variables appended to all CLI
	// invocations (RunPrePush, GitCommitWithHooks, etc.). Use this to
	// pass ENTIRE_CHECKPOINT_TOKEN, GIT_SSL_CAINFO, and similar per-test env.
	ExtraEnv []string

	// DetachedPIDDir is where hooks' detached children record their PIDs once
	// trackDetachedChildren has run; empty otherwise.
	DetachedPIDDir string

	// CheckpointStore, when set (via ForEachBackend), selects the checkpoint
	// storage backend for every spawned CLI/hook by injecting
	// ENTIRE_CHECKPOINTS_PRIMARY into their environment. Empty means the CLI
	// default (git-branch). It must be set before the first checkpoint-creating
	// operation; the InitRepo/InitEntire/GitCommit factory steps create no
	// checkpoints, so setting it right after a factory call is safe.
	CheckpointStore string

	// HooksViaShell runs the commit hooks under `sh -c`, as git runs a hook
	// script, so the test binary is the hook's grandparent rather than its
	// parent. Ancestry tests need it: an owner at depth 0 (the hook's parent)
	// cannot be shadowed by any claim, and a real agent is never the commit
	// hook's immediate parent.
	HooksViaShell bool
}

// NewTestEnv creates a new isolated test environment.
// It creates temp directories for the git repo and agent project files.
// Note: Does NOT change working directory to allow parallel test execution.
// Note: Does NOT use t.Setenv to allow parallel test execution - CLI commands
// receive the env var via cmd.Env instead.
func NewTestEnv(t *testing.T) *TestEnv {
	t.Helper()

	// Resolve symlinks on macOS where /var -> /private/var
	// This ensures the CLI subprocess and test use consistent paths
	repoDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(repoDir); err == nil {
		repoDir = resolved
	}
	claudeProjectDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(claudeProjectDir); err == nil {
		claudeProjectDir = resolved
	}
	openCodeProjectDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(openCodeProjectDir); err == nil {
		openCodeProjectDir = resolved
	}

	env := &TestEnv{
		T:                  t,
		RepoDir:            repoDir,
		ClaudeProjectDir:   claudeProjectDir,
		OpenCodeProjectDir: openCodeProjectDir,
	}

	// Note: Don't use t.Setenv here - it's incompatible with t.Parallel()
	// CLI commands receive ENTIRE_TEST_*_PROJECT_DIR via cmd.Env instead

	return env
}

// Cleanup is a no-op retained for backwards compatibility.
//
// Previously this method restored the working directory after NewTestEnv changed it.
// With the refactor to remove os.Chdir from NewTestEnv:
// - Temp directories are now cleaned up automatically by t.TempDir()
// - Working directory is never changed, so no restoration is needed
//
// This method is kept to avoid breaking existing tests that call defer env.Cleanup().
// New tests should not call this method as it serves no purpose.
//
// Deprecated: This method is a no-op and will be removed in a future version.
func (env *TestEnv) Cleanup() {
	// No-op - temp dirs are cleaned up by t.TempDir()
}

// cliEnv returns the environment variables for CLI execution.
// Includes Claude and OpenCode project dirs so tests work for any agent.
// Delegates to testutil.GitIsolatedEnv() for git config isolation.
func (env *TestEnv) cliEnv() []string {
	base := append(testutil.GitIsolatedEnv(),
		"ENTIRE_TEST_CLAUDE_PROJECT_DIR="+env.ClaudeProjectDir,
		"ENTIRE_TEST_OPENCODE_PROJECT_DIR="+env.OpenCodeProjectDir,
	)
	base = append(base, env.checkpointStoreEnv()...)
	return append(base, env.ExtraEnv...)
}

// checkpointStoreEnv returns the ENTIRE_CHECKPOINTS_PRIMARY override for the
// selected backend, or nil when unset. Included in both cliEnv (RunCLI, resume,
// pre-push) and gitHookEnv (post-commit condensation, prepare-commit-msg) so the
// backend is consistent across every subprocess a test spawns.
func (env *TestEnv) checkpointStoreEnv() []string {
	if env.CheckpointStore == "" {
		return nil
	}
	return []string{settings.EnvCheckpointsPrimary + "=" + env.CheckpointStore}
}

// RunCLI runs the entire CLI with the given arguments and returns stdout.
func (env *TestEnv) RunCLI(args ...string) string {
	env.T.Helper()
	output, err := env.RunCLIWithError(args...)
	if err != nil {
		env.T.Fatalf("CLI command failed: %v\nArgs: %v\nOutput: %s", err, args, output)
	}
	return output
}

// RunCLIWithError runs the entire CLI and returns output and error.
func (env *TestEnv) RunCLIWithError(args ...string) (string, error) {
	env.T.Helper()

	// Run CLI using the shared binary, detached from any controlling TTY
	// so interactive.CanPromptInteractively() returns false in the child.
	cmd := execx.NonInteractive(context.Background(), getTestBinary(), args...)
	cmd.Dir = env.RepoDir
	cmd.Env = env.cliEnv()

	output, err := cmd.CombinedOutput()
	return string(output), err
}

// NewRepoEnv creates a TestEnv with an initialized git repo and Entire.
// This is a convenience factory for tests that need a basic repo setup.
func NewRepoEnv(t *testing.T) *TestEnv {
	t.Helper()
	env := NewTestEnv(t)
	env.InitRepo()
	env.InitEntire()
	return env
}

// NewRepoWithCommit creates a TestEnv with a git repo, Entire, and an initial commit.
// The initial commit contains a README.md and .gitignore (excluding .entire/).
func NewRepoWithCommit(t *testing.T) *TestEnv {
	t.Helper()
	env := NewRepoEnv(t)
	env.WriteFile(".gitignore", ".entire/\n")
	env.WriteFile("README.md", "# Test Repository")
	env.GitAdd(".gitignore")
	env.GitAdd("README.md")
	env.GitCommit("Initial commit")
	return env
}

// NewFeatureBranchEnv creates a TestEnv ready for session testing.
// It initializes the repo, creates an initial commit on main,
// and checks out a feature branch. This is the most common setup
// for session and checkpoint tests since Entire tracking skips main/master.
func NewFeatureBranchEnv(t *testing.T) *TestEnv {
	t.Helper()
	env := NewRepoWithCommit(t)
	env.GitCheckoutNewBranch("feature/test-branch")
	return env
}

// InitRepo initializes a git repository in the test environment.
func (env *TestEnv) InitRepo() {
	env.T.Helper()

	repo, err := git.PlainInit(env.RepoDir, false)
	if err != nil {
		env.T.Fatalf("failed to init git repo: %v", err)
	}
	defer repo.Close()

	// Configure git user for commits
	cfg, err := repo.Config()
	if err != nil {
		env.T.Fatalf("failed to get repo config: %v", err)
	}
	cfg.User.Name = testAuthorName
	cfg.User.Email = testAuthorEmail

	// Disable GPG signing for test commits (prevents failures if user has commit.gpgsign=true globally)
	if cfg.Raw == nil {
		cfg.Raw = config.New()
	}
	cfg.Raw.Section("commit").SetOption("gpgsign", "false")

	// Override any global core.hooksPath so tests use the repo-local hooks directory.
	cfg.Raw.Section("core").SetOption("hooksPath", filepath.Join(env.RepoDir, ".git", "hooks"))

	if err := repo.SetConfig(cfg); err != nil {
		env.T.Fatalf("failed to set repo config: %v", err)
	}

	env.setGitConfigBaseline()
}

func (env *TestEnv) setGitConfigBaseline() {
	env.T.Helper()

	configPath := env.gitConfigPath()
	data, err := os.ReadFile(configPath)
	if err != nil {
		env.T.Fatalf("failed to read %s: %v", configPath, err)
	}

	env.gitConfigSnapshot = string(data)
	if env.gitConfigGuardSet {
		return
	}

	env.gitConfigGuardSet = true
	env.T.Cleanup(func() {
		configPath := env.gitConfigPath()
		currentData, err := os.ReadFile(configPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if _, statErr := os.Stat(env.RepoDir); errors.Is(statErr, os.ErrNotExist) {
					return
				}
			}
			env.T.Fatalf(".git/config guard failed: could not read %s during cleanup: %v", configPath, err)
		}

		current := string(currentData)
		if normalizeGitConfigForGuard(current) == normalizeGitConfigForGuard(env.gitConfigSnapshot) {
			return
		}

		env.T.Fatalf(
			".git/config changed unexpectedly during integration test\nBaseline:\n%s\nCurrent:\n%s",
			env.gitConfigSnapshot,
			current,
		)
	})
}

// AcceptGitConfigChanges updates the .git/config guard baseline after verifying
// the config matches the exact content the test intended to write.
func (env *TestEnv) AcceptGitConfigChanges(expected string) {
	env.T.Helper()

	actual, err := os.ReadFile(env.gitConfigPath())
	if err != nil {
		env.T.Fatalf("failed to read %s: %v", env.gitConfigPath(), err)
	}
	if string(actual) != expected {
		env.T.Fatalf(
			".git/config did not match expected test mutation\nExpected:\n%s\nActual:\n%s",
			expected,
			string(actual),
		)
	}

	env.gitConfigSnapshot = expected
}

func (env *TestEnv) gitConfigPath() string {
	return filepath.Join(env.RepoDir, ".git", "config")
}

var gitConfigGuardRepositoryFormatVersionRE = regexp.MustCompile(`(?m)^([ \t]*)repositoryformatversion = [01]$`)

var gitConfigGuardTransportPromisorRemoteRE = regexp.MustCompile(
	`(?m)^\[remote "(?:(?:https?|ssh|file)://|/|[A-Za-z]:[\\/]|[^"\n]+@[^"\n]+:[^"\n]+).+"\]\n(?:[ \t]+(?:promisor = true|partialclonefilter = blob:none|skipFetchAll = true)\n?){2,3}`,
)

func normalizeGitConfigForGuard(content string) string {
	content = gitConfigGuardRepositoryFormatVersionRE.ReplaceAllString(content, `${1}repositoryformatversion = <normalized>`)
	// Deliberately ignore only the URL-keyed remote sections written during
	// filtered fetches: git's promisor+partialclonefilter pair plus the
	// skipFetchAll stamp the CLI adds so bulk fetches skip the entry. A section
	// without the full promisor pair (or with any other key) still fails loudly.
	content = gitConfigGuardTransportPromisorRemoteRE.ReplaceAllStringFunc(content, func(section string) string {
		if strings.Contains(section, "promisor = true") && strings.Contains(section, "partialclonefilter = blob:none") {
			return ""
		}
		return section
	})
	return content
}

// InitEntire initializes the .entire directory with the specified strategy.
func (env *TestEnv) InitEntire() {
	env.InitEntireWithOptions(nil)
}

// InitEntireWithOptions initializes the .entire directory with the specified strategy and options.
func (env *TestEnv) InitEntireWithOptions(strategyOptions map[string]any) {
	env.T.Helper()
	env.initEntireInternal(strategyOptions)
}

// InitEntireWithAgent initializes an Entire test environment with a specific agent.
// The agent name is for test documentation only — the CLI resolves the agent from
// hook commands and checkpoint metadata, not from settings.json.
func (env *TestEnv) InitEntireWithAgent(_ types.AgentName) {
	env.T.Helper()
	env.initEntireInternal(nil)
}

// initEntireInternal is the common implementation for InitEntire variants.
func (env *TestEnv) initEntireInternal(strategyOptions map[string]any) {
	env.T.Helper()

	// Create .entire directory structure
	entireDir := filepath.Join(env.RepoDir, ".entire")
	if err := os.MkdirAll(entireDir, 0o755); err != nil {
		env.T.Fatalf("failed to create .entire directory: %v", err)
	}

	// Create tmp directory
	tmpDir := filepath.Join(entireDir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		env.T.Fatalf("failed to create .entire/tmp directory: %v", err)
	}

	// Write settings.json
	// Note: The agent name is NOT stored in settings.json — the CLI determines
	// the agent from installed hooks (detect presence) or checkpoint metadata.
	// The settings parser uses DisallowUnknownFields(), so only recognized fields are allowed.
	// Tests invoke hooks explicitly via getTestBinary() rather than relying on
	// git-triggered ones, which resolve "entire" through PATH and would run
	// whatever build happens to be installed.
	settings := map[string]any{
		"enabled": true,
	}
	if strategyOptions == nil {
		strategyOptions = make(map[string]any)
	}
	if _, exists := strategyOptions["filtered_fetches"]; !exists {
		strategyOptions["filtered_fetches"] = true
	}
	if len(strategyOptions) > 0 {
		settings["strategy_options"] = strategyOptions
	}
	data, err := jsonutil.MarshalIndentWithNewline(settings, "", "  ")
	if err != nil {
		env.T.Fatalf("failed to marshal settings: %v", err)
	}
	settingsPath := filepath.Join(entireDir, paths.SettingsFileName)
	if err := os.WriteFile(settingsPath, data, 0o644); err != nil {
		env.T.Fatalf("failed to write %s: %v", paths.SettingsFileName, err)
	}
}

// WriteFile creates a file with the given content in the test repo.
// It creates parent directories as needed.
func (env *TestEnv) WriteFile(path, content string) {
	env.T.Helper()

	fullPath := filepath.Join(env.RepoDir, path)

	// Create parent directories
	dir := filepath.Dir(fullPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		env.T.Fatalf("failed to create directory %s: %v", dir, err)
	}

	if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
		env.T.Fatalf("failed to write file %s: %v", path, err)
	}
}

// ReadFile reads a file from the test repo.
func (env *TestEnv) ReadFile(path string) string {
	env.T.Helper()

	fullPath := filepath.Join(env.RepoDir, path)
	data, err := os.ReadFile(fullPath)
	if err != nil {
		env.T.Fatalf("failed to read file %s: %v", path, err)
	}
	return string(data)
}

// FileExists checks if a file exists in the test repo.
func (env *TestEnv) FileExists(path string) bool {
	env.T.Helper()

	fullPath := filepath.Join(env.RepoDir, path)
	_, err := os.Stat(fullPath)
	return err == nil
}

// GitAdd stages files for commit.
func (env *TestEnv) GitAdd(paths ...string) {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	worktree, err := repo.Worktree()
	if err != nil {
		env.T.Fatalf("failed to get worktree: %v", err)
	}

	for _, path := range paths {
		if _, err := worktree.Add(path); err != nil {
			env.T.Fatalf("failed to add file %s: %v", path, err)
		}
	}
}

// GitCommit creates a commit with all staged files.
func (env *TestEnv) GitCommit(message string) {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	worktree, err := repo.Worktree()
	if err != nil {
		env.T.Fatalf("failed to get worktree: %v", err)
	}

	_, err = worktree.Commit(message, &git.CommitOptions{
		Author: &object.Signature{
			Name:  testAuthorName,
			Email: testAuthorEmail,
			When:  time.Now(),
		},
	})
	if err != nil {
		env.T.Fatalf("failed to commit: %v", err)
	}
}

// GitCommitWithCheckpointID creates a commit with Entire-Checkpoint trailer.
// This simulates commits.
func (env *TestEnv) GitCommitWithCheckpointID(message, checkpointID string) {
	env.T.Helper()

	// Format message with checkpoint trailer
	fullMessage := message + "\n\nEntire-Checkpoint: " + checkpointID + "\n"

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	worktree, err := repo.Worktree()
	if err != nil {
		env.T.Fatalf("failed to get worktree: %v", err)
	}

	_, err = worktree.Commit(fullMessage, &git.CommitOptions{
		Author: &object.Signature{
			Name:  testAuthorName,
			Email: testAuthorEmail,
			When:  time.Now(),
		},
	})
	if err != nil {
		env.T.Fatalf("failed to commit: %v", err)
	}
}

// GitCommitWithMultipleCheckpoints creates a commit with multiple Entire-Checkpoint trailers.
// This simulates a GitHub squash merge commit where multiple individual commits with
// checkpoint trailers are combined into a single commit message.
func (env *TestEnv) GitCommitWithMultipleCheckpoints(message string, checkpointIDs []string) {
	env.T.Helper()

	// Format message with multiple checkpoint trailers (simulating squash merge format)
	var sb strings.Builder
	sb.WriteString(message)
	sb.WriteString("\n\n")
	for _, cpID := range checkpointIDs {
		sb.WriteString("Entire-Checkpoint: " + cpID + "\n")
	}

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	worktree, err := repo.Worktree()
	if err != nil {
		env.T.Fatalf("failed to get worktree: %v", err)
	}

	_, err = worktree.Commit(sb.String(), &git.CommitOptions{
		Author: &object.Signature{
			Name:  testAuthorName,
			Email: testAuthorEmail,
			When:  time.Now(),
		},
	})
	if err != nil {
		env.T.Fatalf("failed to commit: %v", err)
	}
}

// WriteSettings writes arbitrary JSON to .entire/settings.json. Used in
// tests that need to seed specific config shapes before running a CLI
// command. Overwrites any existing file.
func (env *TestEnv) WriteSettings(m map[string]any) {
	env.T.Helper()
	dir := filepath.Join(env.RepoDir, ".entire")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		env.T.Fatalf("mkdir .entire: %v", err)
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		env.T.Fatalf("marshal settings: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), data, 0o600); err != nil {
		env.T.Fatalf("write settings.json: %v", err)
	}
}

// composeReviewPromptForTest mirrors the prompt shape runReview composes
// so integration tests can assert against the same ReviewPrompt format
// that spawn would produce.
func composeReviewPromptForTest(skills []string) string {
	if len(skills) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("Please run these review skills in order:\n")
	for i, skill := range skills {
		fmt.Fprintf(&sb, "  %d. %s\n", i+1, skill)
	}
	return sb.String()
}

// GetHeadHash returns the current HEAD commit hash.
func (env *TestEnv) GetHeadHash() string {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	head, err := repo.Head()
	if err != nil {
		env.T.Fatalf("failed to get HEAD: %v", err)
	}

	return head.Hash().String()
}

// GetGitLog returns a list of commit hashes from HEAD.
func (env *TestEnv) GetGitLog() []string {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	head, err := repo.Head()
	if err != nil {
		env.T.Fatalf("failed to get HEAD: %v", err)
	}

	commitIter, err := repo.Log(&git.LogOptions{From: head.Hash()})
	if err != nil {
		env.T.Fatalf("failed to get log: %v", err)
	}

	var commits []string
	err = commitIter.ForEach(func(c *object.Commit) error {
		commits = append(commits, c.Hash.String())
		return nil
	})
	if err != nil {
		env.T.Fatalf("failed to iterate commits: %v", err)
	}

	return commits
}

// GitCheckoutNewBranch creates and checks out a new branch.
// Uses git CLI instead of go-git to work around go-git v5 bug where Checkout
// deletes untracked files (see https://github.com/go-git/go-git/issues/970).
func (env *TestEnv) GitCheckoutNewBranch(branchName string) {
	env.T.Helper()

	cmd := exec.CommandContext(env.T.Context(), "git", "checkout", "-b", branchName)
	cmd.Dir = env.RepoDir
	cmd.Env = testutil.GitIsolatedEnv()
	if output, err := cmd.CombinedOutput(); err != nil {
		env.T.Fatalf("failed to checkout new branch %s: %v\nOutput: %s", branchName, err, output)
	}
}

// GetCurrentBranch returns the current branch name.
func (env *TestEnv) GetCurrentBranch() string {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	head, err := repo.Head()
	if err != nil {
		env.T.Fatalf("failed to get HEAD: %v", err)
	}

	if !head.Name().IsBranch() {
		return "" // Detached HEAD
	}

	return head.Name().Short()
}

// PendingCheckpoint mirrors strategy.PendingCheckpoint for test assertions.
type PendingCheckpoint struct {
	ID               string
	Message          string
	MetadataDir      string
	Date             time.Time
	IsTaskCheckpoint bool
	ToolUseID        string
	IsLogsOnly       bool
	CondensationID   string
}

// ListPendingCheckpoints returns the session's pending checkpoints using the CLI.
func (env *TestEnv) ListPendingCheckpoints() []PendingCheckpoint {
	env.T.Helper()

	// Run `checkpoint list --pending --json` using the shared binary; its JSON
	// keeps the shape the removed `rewind --list` produced. Parse stdout only —
	// any notice goes to stderr.
	cmd := exec.CommandContext(env.T.Context(), getTestBinary(), "checkpoint", "list", "--pending", "--json")
	cmd.Dir = env.RepoDir
	cmd.Env = env.cliEnv()

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		env.T.Fatalf("checkpoint list --pending --json failed: %v\nOutput: %s\nStderr: %s", err, output, stderr.String())
	}

	// Parse JSON output
	var jsonPoints []struct {
		ID               string `json:"id"`
		Message          string `json:"message"`
		MetadataDir      string `json:"metadata_dir"`
		Date             string `json:"date"`
		IsTaskCheckpoint bool   `json:"is_task_checkpoint"`
		ToolUseID        string `json:"tool_use_id"`
		IsLogsOnly       bool   `json:"is_logs_only"`
		CondensationID   string `json:"condensation_id"`
	}

	if err := json.Unmarshal(output, &jsonPoints); err != nil {
		env.T.Fatalf("failed to parse pending checkpoints: %v\nOutput: %s", err, output)
	}

	points := make([]PendingCheckpoint, len(jsonPoints))
	for i, jp := range jsonPoints {
		date, err := time.Parse(time.RFC3339, jp.Date)
		if err != nil {
			env.T.Fatalf("failed to parse pending checkpoint date %q: %v", jp.Date, err)
		}
		points[i] = PendingCheckpoint{
			ID:               jp.ID,
			Message:          jp.Message,
			MetadataDir:      jp.MetadataDir,
			Date:             date,
			IsTaskCheckpoint: jp.IsTaskCheckpoint,
			ToolUseID:        jp.ToolUseID,
			IsLogsOnly:       jp.IsLogsOnly,
			CondensationID:   jp.CondensationID,
		}
	}

	return points
}

// BranchExists checks if a branch exists in the repository.
func (env *TestEnv) BranchExists(branchName string) bool {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	_, err = repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	return err == nil
}

// GetCommitMessage returns the commit message for the given commit hash.
func (env *TestEnv) GetCommitMessage(hash string) string {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	commitHash := plumbing.NewHash(hash)
	commit, err := repo.CommitObject(commitHash)
	if err != nil {
		env.T.Fatalf("failed to get commit %s: %v", hash, err)
	}

	return commit.Message
}

// FileExistsInBranch checks if a file exists in a specific branch's tree.
func (env *TestEnv) FileExistsInBranch(branchName, filePath string) bool {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	// Get the branch reference
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	if err != nil {
		// Try as a remote-style ref
		ref, err = repo.Reference(plumbing.ReferenceName("refs/heads/"+branchName), true)
		if err != nil {
			return false
		}
	}

	// Get the commit
	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return false
	}

	// Get the tree
	tree, err := commit.Tree()
	if err != nil {
		return false
	}

	// Check if file exists
	_, err = tree.File(filePath)
	return err == nil
}

// ReadFileFromBranch reads a file's content from a specific branch's tree.
// Returns the content and true if found, empty string and false if not found.
func (env *TestEnv) ReadFileFromBranch(branchName, filePath string) (string, bool) {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	// Get the branch reference
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	if err != nil {
		// Try as a remote-style ref
		ref, err = repo.Reference(plumbing.ReferenceName("refs/heads/"+branchName), true)
		if err != nil {
			return "", false
		}
	}

	// Get the commit
	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return "", false
	}

	// Get the tree
	tree, err := commit.Tree()
	if err != nil {
		return "", false
	}

	// Get the file
	file, err := tree.File(filePath)
	if err != nil {
		return "", false
	}

	// Get the content
	content, err := file.Contents()
	if err != nil {
		return "", false
	}

	return content, true
}

// AssertCheckpointContainsSession verifies that the checkpoint summary includes
// a session with the given session ID by reading per-session metadata from the
// metadata branch.
func (env *TestEnv) AssertCheckpointContainsSession(t *testing.T, summary checkpoint.CheckpointSummary, sessionID string) {
	t.Helper()
	for _, s := range summary.Sessions {
		if env.sessionMetadataMatchesID(s.Metadata, sessionID) {
			return
		}
	}
	t.Errorf("Checkpoint did not include session %q", sessionID)
}

// AssertCheckpointExcludesSession verifies that the checkpoint summary does NOT
// include a session with the given session ID.
func (env *TestEnv) AssertCheckpointExcludesSession(t *testing.T, summary checkpoint.CheckpointSummary, sessionID string) {
	t.Helper()
	for _, s := range summary.Sessions {
		if env.sessionMetadataMatchesID(s.Metadata, sessionID) {
			t.Errorf("Checkpoint incorrectly included session %q", sessionID)
			return
		}
	}
}

// sessionMetadataMatchesID reads session metadata from the metadata branch and
// checks if it belongs to the given session ID.
func (env *TestEnv) sessionMetadataMatchesID(metadataPath, sessionID string) bool {
	// Strip leading slash — git tree paths are relative
	cleanPath := strings.TrimPrefix(metadataPath, "/")
	content, found := env.ReadFileFromBranch(paths.MetadataBranchName, cleanPath)
	if !found {
		return false
	}
	var meta checkpoint.Metadata
	if err := json.Unmarshal([]byte(content), &meta); err != nil {
		return false
	}
	return meta.SessionID == sessionID
}

// GetLatestCommitMessageOnBranch returns the commit message of the latest commit on the given branch.
func (env *TestEnv) GetLatestCommitMessageOnBranch(branchName string) string {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	// Get the branch reference
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	if err != nil {
		env.T.Fatalf("failed to get branch %s reference: %v", branchName, err)
	}

	// Get the commit
	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		env.T.Fatalf("failed to get commit object: %v", err)
	}

	return commit.Message
}

// GitCommitWithHooks stages and commits files, simulating the prepare-commit-msg
// and post-commit hooks as a human (with TTY). This is the default for tests.
func (env *TestEnv) GitCommitWithHooks(message string, files ...string) {
	env.T.Helper()
	env.gitCommitWithHooks(message, true, files...)
}

// GitCommitWithHooksAsAgent is like GitCommitWithHooks but simulates
// an agent commit (no TTY). This triggers the fast path in PrepareCommitMsg that
// skips content detection and interactive prompts for ACTIVE sessions.
func (env *TestEnv) GitCommitWithHooksAsAgent(message string, files ...string) {
	env.T.Helper()
	env.gitCommitWithHooks(message, false, files...)
}

// prepareCommitMsgCmd builds the prepare-commit-msg hook command. When
// simulateTTY is true, ENTIRE_TEST_TTY=1 forces interactive=true (an in-test
// stand-in for a real terminal — Setsid can't synthesize a TTY). When false,
// the child runs in a new session without a controlling terminal so its
// /dev/tty probe fails and CanPromptInteractively() returns false.
func (env *TestEnv) prepareCommitMsgCmd(simulateTTY bool, hookArgs ...string) *exec.Cmd {
	name, args := env.hookArgv(append([]string{"hooks", "git", "prepare-commit-msg"}, hookArgs...)...)
	var cmd *exec.Cmd
	if simulateTTY {
		cmd = exec.CommandContext(env.T.Context(), name, args...)
		cmd.Env = env.gitHookEnv("ENTIRE_TEST_TTY=1")
	} else {
		cmd = execx.NonInteractive(context.Background(), name, args...)
		cmd.Env = env.gitHookEnv()
	}
	cmd.Dir = env.RepoDir
	return cmd
}

// hookArgv returns the program and arguments that run the CLI with args as a
// git hook: the binary itself, or under sh when HooksViaShell is set. The
// trailing exit keeps sh from replacing itself with the binary.
func (env *TestEnv) hookArgv(args ...string) (string, []string) {
	if !env.HooksViaShell {
		return getTestBinary(), args
	}
	return "sh", append([]string{"-c", `"$0" "$@"; exit $?`, getTestBinary()}, args...)
}

// gitCommitWithHooks is the shared implementation for committing with Entire's git hooks.
func (env *TestEnv) gitCommitWithHooks(message string, simulateTTY bool, files ...string) {
	env.T.Helper()

	// Stage files using go-git
	for _, file := range files {
		env.GitAdd(file)
	}

	// Create a temp file for the commit message (prepare-commit-msg hook modifies this)
	msgFile := env.commitMsgFile()
	if err := os.WriteFile(msgFile, []byte(message), 0o644); err != nil {
		env.T.Fatalf("failed to write commit message file: %v", err)
	}

	// Run prepare-commit-msg hook using the shared binary.
	// Pass source="message" to match real `git commit -m` behavior.
	prepCmd := env.prepareCommitMsgCmd(simulateTTY, msgFile, "message")
	prepCmd.Env = append(prepCmd.Env, gitNoEditorEnv)
	if output, err := prepCmd.CombinedOutput(); err != nil {
		env.T.Logf("prepare-commit-msg output: %s", output)
		// Don't fail - hook may silently succeed
	}

	// Read the modified message
	modifiedMsg, err := os.ReadFile(msgFile)
	if err != nil {
		env.T.Fatalf("failed to read modified commit message: %v", err)
	}

	// Create the commit using go-git with the modified message
	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	worktree, err := repo.Worktree()
	if err != nil {
		env.T.Fatalf("failed to get worktree: %v", err)
	}

	_, err = worktree.Commit(string(modifiedMsg), &git.CommitOptions{
		Author: &object.Signature{
			Name:  testAuthorName,
			Email: testAuthorEmail,
			When:  time.Now(),
		},
	})
	if err != nil {
		env.T.Fatalf("failed to commit: %v", err)
	}

	// Run post-commit hook using the shared binary
	// This triggers condensation if the commit has an Entire-Checkpoint trailer
	postName, postArgs := env.hookArgv("hooks", "git", "post-commit")
	postCmd := exec.CommandContext(env.T.Context(), postName, postArgs...)
	postCmd.Dir = env.RepoDir
	postCmd.Env = env.gitHookEnv()
	if output, err := postCmd.CombinedOutput(); err != nil {
		env.T.Logf("post-commit output: %s", output)
		// Don't fail - hook may silently succeed
	}
}

func (env *TestEnv) gitHookEnv(extra ...string) []string {
	envVars := append(testutil.GitIsolatedEnv(),
		"ENTIRE_TEST_OPENCODE_PROJECT_DIR="+env.OpenCodeProjectDir,
		"ENTIRE_TEST_OPENCODE_MOCK_EXPORT=1",
		// As for a commit that opens the editor, whatever the developer's
		// shell exports; see gitNoEditorEnv.
		"GIT_EDITOR=true",
	)
	// Propagate per-test overrides (e.g. agent project/store dirs) to hook
	// subprocesses. Empty for tests that don't set ExtraEnv.
	envVars = append(envVars, env.ExtraEnv...)
	envVars = append(envVars, env.checkpointStoreEnv()...)
	return append(envVars, extra...)
}

// gitNoEditorEnv is what git sets for its commit hooks when it does not open
// the editor (-m/-F, --no-edit, -C); appended after gitHookEnv, it wins.
const gitNoEditorEnv = "GIT_EDITOR=:"

// GitCommitAmendWithHooks amends the last commit with Entire's git hooks.
// This simulates `git commit --amend` with the prepare-commit-msg and post-commit hooks.
// The prepare-commit-msg hook is called with "commit" source to indicate an amend.
// It returns the post-commit hook's combined output.
func (env *TestEnv) GitCommitAmendWithHooks(message string, files ...string) string {
	env.T.Helper()

	// Stage any additional files
	for _, file := range files {
		env.GitAdd(file)
	}

	// Write commit message to temp file
	msgFile := env.commitMsgFile()
	if err := os.WriteFile(msgFile, []byte(message), 0o644); err != nil {
		env.T.Fatalf("failed to write commit message file: %v", err)
	}

	// Run prepare-commit-msg hook with "commit" source (indicates amend).
	// Set ENTIRE_TEST_TTY=1 to simulate human (amend is always a human operation).
	prepCmd := exec.CommandContext(env.T.Context(), getTestBinary(), "hooks", "git", "prepare-commit-msg", msgFile, "commit")
	prepCmd.Dir = env.RepoDir
	prepCmd.Env = env.gitHookEnv("ENTIRE_TEST_TTY=1")
	if output, err := prepCmd.CombinedOutput(); err != nil {
		env.T.Logf("prepare-commit-msg (amend) output: %s", output)
	}

	// Read the modified message
	modifiedMsg, err := os.ReadFile(msgFile)
	if err != nil {
		env.T.Fatalf("failed to read modified commit message: %v", err)
	}

	// Amend the commit using go-git
	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	worktree, err := repo.Worktree()
	if err != nil {
		env.T.Fatalf("failed to get worktree: %v", err)
	}

	_, err = worktree.Commit(string(modifiedMsg), &git.CommitOptions{
		Author: &object.Signature{
			Name:  testAuthorName,
			Email: testAuthorEmail,
			When:  time.Now(),
		},
		Amend: true,
	})
	if err != nil {
		env.T.Fatalf("failed to amend commit: %v", err)
	}

	// Run post-commit hook
	postCmd := exec.CommandContext(env.T.Context(), getTestBinary(), "hooks", "git", "post-commit")
	postCmd.Dir = env.RepoDir
	postCmd.Env = env.gitHookEnv()
	output, err := postCmd.CombinedOutput()
	if err != nil {
		env.T.Logf("post-commit (amend) output: %s", output)
	}
	return string(output)
}

// GitPostRewriteWithHooks runs the git post-rewrite hook with the provided
// old->new commit mappings. Each mapping is a pair of commit SHAs.
func (env *TestEnv) GitPostRewriteWithHooks(rewriteType string, mappings ...[2]string) {
	env.T.Helper()

	var input strings.Builder
	for _, mapping := range mappings {
		input.WriteString(mapping[0])
		input.WriteByte(' ')
		input.WriteString(mapping[1])
		input.WriteByte('\n')
	}

	cmd := exec.CommandContext(env.T.Context(), getTestBinary(), "hooks", "git", "post-rewrite", rewriteType)
	cmd.Dir = env.RepoDir
	cmd.Env = env.gitHookEnv()
	cmd.Stdin = strings.NewReader(input.String())
	if output, err := cmd.CombinedOutput(); err != nil {
		env.T.Fatalf("post-rewrite hook failed: %v\nOutput: %s", err, output)
	}
}

// GitCommitWithTrailerRemoved stages and commits files, simulating what happens when
// a user removes the Entire-Checkpoint trailer during commit message editing.
// This tests the opt-out behavior where removing the trailer skips condensation.
func (env *TestEnv) GitCommitWithTrailerRemoved(message string, files ...string) {
	env.T.Helper()

	// Stage files using go-git
	for _, file := range files {
		env.GitAdd(file)
	}

	// Create a temp file for the commit message (prepare-commit-msg hook modifies this)
	msgFile := env.commitMsgFile()
	if err := os.WriteFile(msgFile, []byte(message), 0o644); err != nil {
		env.T.Fatalf("failed to write commit message file: %v", err)
	}

	// Run prepare-commit-msg hook using the shared binary.
	// Set ENTIRE_TEST_TTY=1 to simulate human (this tests the editor flow where
	// the user removes the trailer before committing).
	prepCmd := exec.CommandContext(env.T.Context(), getTestBinary(), "hooks", "git", "prepare-commit-msg", msgFile)
	prepCmd.Dir = env.RepoDir
	prepCmd.Env = env.gitHookEnv("ENTIRE_TEST_TTY=1")
	if output, err := prepCmd.CombinedOutput(); err != nil {
		env.T.Logf("prepare-commit-msg output: %s", output)
	}

	// Read the modified message (with trailer added by hook)
	modifiedMsg, err := os.ReadFile(msgFile)
	if err != nil {
		env.T.Fatalf("failed to read modified commit message: %v", err)
	}

	// REMOVE the Entire-Checkpoint trailer (simulating user editing the message)
	lines := strings.Split(string(modifiedMsg), "\n")
	var cleanedLines []string
	for _, line := range lines {
		// Skip the trailer and the comments about it
		if strings.HasPrefix(line, "Entire-Checkpoint:") {
			continue
		}
		if strings.Contains(line, "Remove the Entire-Checkpoint trailer") {
			continue
		}
		if strings.Contains(line, "trailer will be added to your next commit") {
			continue
		}
		cleanedLines = append(cleanedLines, line)
	}
	cleanedMsg := strings.TrimRight(strings.Join(cleanedLines, "\n"), "\n") + "\n"

	// Create the commit using go-git with the cleaned message (no trailer)
	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	worktree, err := repo.Worktree()
	if err != nil {
		env.T.Fatalf("failed to get worktree: %v", err)
	}

	_, err = worktree.Commit(cleanedMsg, &git.CommitOptions{
		Author: &object.Signature{
			Name:  testAuthorName,
			Email: testAuthorEmail,
			When:  time.Now(),
		},
	})
	if err != nil {
		env.T.Fatalf("failed to commit: %v", err)
	}

	// Run post-commit hook - since trailer was removed, no condensation should happen
	postCmd := exec.CommandContext(env.T.Context(), getTestBinary(), "hooks", "git", "post-commit")
	postCmd.Dir = env.RepoDir
	postCmd.Env = env.gitHookEnv()
	if output, err := postCmd.CombinedOutput(); err != nil {
		env.T.Logf("post-commit output: %s", output)
	}
}

// GitRm stages file deletions using git rm.
func (env *TestEnv) GitRm(paths ...string) {
	env.T.Helper()

	args := append([]string{"rm", "--"}, paths...)
	cmd := exec.CommandContext(env.T.Context(), "git", args...)
	cmd.Dir = env.RepoDir
	cmd.Env = testutil.GitIsolatedEnv()
	if output, err := cmd.CombinedOutput(); err != nil {
		env.T.Fatalf("git rm failed: %v\nOutput: %s", err, output)
	}
}

// GitCommitStagedWithHooks commits whatever is already staged (without adding files first),
// running the prepare-commit-msg and post-commit hooks like a real workflow.
// Use this after GitRm or when files are already staged.
func (env *TestEnv) GitCommitStagedWithHooks(message string) {
	env.T.Helper()
	env.gitCommitStagedWithHooks(message, true)
}

// gitCommitStagedWithHooks is the shared implementation for committing staged changes with hooks.
func (env *TestEnv) gitCommitStagedWithHooks(message string, simulateTTY bool) {
	env.T.Helper()

	// Create a temp file for the commit message (prepare-commit-msg hook modifies this)
	msgFile := env.commitMsgFile()
	if err := os.WriteFile(msgFile, []byte(message), 0o644); err != nil {
		env.T.Fatalf("failed to write commit message file: %v", err)
	}

	// Run prepare-commit-msg hook using the shared binary.
	prepCmd := env.prepareCommitMsgCmd(simulateTTY, msgFile, "message")
	prepCmd.Env = append(prepCmd.Env, gitNoEditorEnv)
	if output, err := prepCmd.CombinedOutput(); err != nil {
		env.T.Logf("prepare-commit-msg output: %s", output)
	}

	// Read the modified message
	modifiedMsg, err := os.ReadFile(msgFile)
	if err != nil {
		env.T.Fatalf("failed to read modified commit message: %v", err)
	}

	// Create the commit using go-git with the modified message
	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	worktree, err := repo.Worktree()
	if err != nil {
		env.T.Fatalf("failed to get worktree: %v", err)
	}

	_, err = worktree.Commit(string(modifiedMsg), &git.CommitOptions{
		Author: &object.Signature{
			Name:  testAuthorName,
			Email: testAuthorEmail,
			When:  time.Now(),
		},
	})
	if err != nil {
		env.T.Fatalf("failed to commit: %v", err)
	}

	// Run post-commit hook
	postCmd := exec.CommandContext(env.T.Context(), getTestBinary(), "hooks", "git", "post-commit")
	postCmd.Dir = env.RepoDir
	postCmd.Env = env.gitHookEnv()
	if output, err := postCmd.CombinedOutput(); err != nil {
		env.T.Logf("post-commit output: %s", output)
	}
}

// ListBranchesWithPrefix returns all branches that start with the given prefix.
func (env *TestEnv) ListBranchesWithPrefix(prefix string) []string {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	refs, err := repo.References()
	if err != nil {
		env.T.Fatalf("failed to get references: %v", err)
	}

	var branches []string
	if err := refs.ForEach(func(ref *plumbing.Reference) error {
		name := ref.Name().Short()
		if len(name) >= len(prefix) && name[:len(prefix)] == prefix {
			branches = append(branches, name)
		}
		return nil
	}); err != nil {
		env.T.Fatalf("failed to iterate references: %v", err)
	}

	return branches
}

// GetLatestCheckpointID returns the most recent checkpoint ID from the entire/checkpoints/v1 branch.
// This is used by tests that previously extracted the checkpoint ID from commit message trailers.
// Now that active branch commits are clean (no trailers), we get the ID from the sessions branch.
// Fatals if the checkpoint ID cannot be found, with detailed context about what was found.
func (env *TestEnv) GetLatestCheckpointID() string {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	// Get the entire/checkpoints/v1 branch
	refName := plumbing.NewBranchReferenceName(paths.MetadataBranchName)
	ref, err := repo.Reference(refName, true)
	if err != nil {
		env.T.Fatalf("failed to get %s branch: %v", paths.MetadataBranchName, err)
	}

	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		env.T.Fatalf("failed to get commit: %v", err)
	}

	// Extract checkpoint ID from commit message
	// Format: "Checkpoint: <12-hex-char-id>\n\nSession: ...\nStrategy: ..."
	for _, line := range strings.Split(commit.Message, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Checkpoint: ") {
			return strings.TrimPrefix(line, "Checkpoint: ")
		}
	}

	env.T.Fatalf("could not find checkpoint ID in %s branch commit message:\n%s",
		paths.MetadataBranchName, commit.Message)
	return ""
}

// TryGetLatestCheckpointID returns the most recent checkpoint ID from the entire/checkpoints/v1 branch.
// Returns empty string if the branch doesn't exist or has no checkpoint commits yet.
// Use this when you need to check if a checkpoint exists without failing the test.
func (env *TestEnv) TryGetLatestCheckpointID() string {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		return ""
	}
	defer repo.Close()

	// Get the entire/checkpoints/v1 branch
	refName := plumbing.NewBranchReferenceName(paths.MetadataBranchName)
	ref, err := repo.Reference(refName, true)
	if err != nil {
		return ""
	}

	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return ""
	}

	// Extract checkpoint ID from commit message
	// Format: "Checkpoint: <12-hex-char-id>\n\nSession: ...\nStrategy: ..."
	for _, line := range strings.Split(commit.Message, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Checkpoint: ") {
			return strings.TrimPrefix(line, "Checkpoint: ")
		}
	}

	return ""
}

// GetCheckpointIDFromCommitMessage extracts the Entire-Checkpoint trailer from a commit message.
// Returns empty string if no trailer found.
func (env *TestEnv) GetCheckpointIDFromCommitMessage(commitSHA string) string {
	env.T.Helper()

	msg := env.GetCommitMessage(commitSHA)
	cpID, found := trailers.ParseCheckpoint(msg)
	if !found {
		return ""
	}
	return cpID.String()
}

// GetLatestCheckpointIDFromHistory walks backwards from HEAD on the active branch
// and returns the checkpoint ID from the first commit that has an Entire-Checkpoint trailer.
// This verifies that condensation actually happened (commit has trailer) without relying
// on timestamp-based matching.
func (env *TestEnv) GetLatestCheckpointIDFromHistory() string {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	head, err := repo.Head()
	if err != nil {
		env.T.Fatalf("failed to get HEAD: %v", err)
	}

	commitIter, err := repo.Log(&git.LogOptions{From: head.Hash()})
	if err != nil {
		env.T.Fatalf("failed to iterate commits: %v", err)
	}

	var checkpointID string
	//nolint:errcheck // ForEach callback handles errors
	commitIter.ForEach(func(c *object.Commit) error {
		if cpID, found := trailers.ParseCheckpoint(c.Message); found {
			checkpointID = cpID.String()
			return errors.New("stop iteration") // Found it, stop
		}
		return nil
	})

	if checkpointID == "" {
		env.T.Fatalf("no commit with Entire-Checkpoint trailer found in history")
	}

	return checkpointID
}

// ShardedCheckpointPath returns the sharded path for a checkpoint ID.
// Format: <id[:2]>/<id[2:]>
// Delegates to id.CheckpointID.Path() for consistency.
func ShardedCheckpointPath(checkpointID string) string {
	return id.CheckpointID(checkpointID).Path()
}

// SessionFilePath returns the path to a session file within a checkpoint.
// Session files are stored in numbered subdirectories using 0-based indexing (e.g., 0/full.jsonl).
// This function constructs the path for the first (default) session.
func SessionFilePath(checkpointID string, fileName string) string {
	return id.CheckpointID(checkpointID).Path() + "/0/" + fileName
}

// CheckpointSummaryPath returns the path to the root metadata.json (CheckpointSummary) for a checkpoint.
func CheckpointSummaryPath(checkpointID string) string {
	return id.CheckpointID(checkpointID).Path() + "/" + paths.MetadataFileName
}

// SessionMetadataPath returns the path to the session-level metadata.json for a checkpoint.
func SessionMetadataPath(checkpointID string) string {
	return SessionFilePath(checkpointID, paths.MetadataFileName)
}

// CheckpointTaskFilePath returns the path to a materialized subagent task file
// under a checkpoint's tasks/<tool-use-id>/ subtree.
func CheckpointTaskFilePath(checkpointID, toolUseID, fileName string) string {
	return id.CheckpointID(checkpointID).Path() + "/tasks/" + toolUseID + "/" + fileName
}

// CheckpointValidation contains expected values for checkpoint validation.
type CheckpointValidation struct {
	// CheckpointID is the expected checkpoint ID
	CheckpointID string

	// SessionID is the expected session ID
	SessionID string

	// Strategy is the expected strategy name
	Strategy string

	// FilesTouched are the expected files in files_touched
	FilesTouched []string

	// ExpectedPrompts are strings that should appear in prompt.txt
	ExpectedPrompts []string

	// ExpectedTranscriptContent are strings that should appear in full.jsonl
	ExpectedTranscriptContent []string

	// CheckpointsCount is the expected checkpoint count (0 means don't validate)
	CheckpointsCount int
}

// ValidateCheckpoint performs comprehensive validation of a checkpoint on the metadata branch.
// It validates:
// - Root metadata.json (CheckpointSummary) structure and expected fields
// - Session metadata.json (Metadata) structure and expected fields
// - Transcript file (full.jsonl) is valid JSONL and contains expected content
// - Content hash file (content_hash.txt) matches SHA256 of transcript
// - Prompt file (prompt.txt) contains expected prompts
func (env *TestEnv) ValidateCheckpoint(v CheckpointValidation) {
	env.T.Helper()

	// Validate root metadata.json (CheckpointSummary)
	env.validateCheckpointSummary(v)

	// Validate session metadata.json (Metadata)
	env.validateSessionMetadata(v)

	// Validate transcript is valid JSONL
	env.validateTranscriptJSONL(v.CheckpointID, v.ExpectedTranscriptContent)

	// Validate content hash matches transcript
	env.validateContentHash(v.CheckpointID)

	// Validate prompt.txt contains expected prompts
	if len(v.ExpectedPrompts) > 0 {
		env.validatePromptContent(v.CheckpointID, v.ExpectedPrompts)
	}
}

// validateCheckpointSummary validates the root metadata.json (CheckpointSummary).
func (env *TestEnv) validateCheckpointSummary(v CheckpointValidation) {
	env.T.Helper()

	summaryPath := CheckpointSummaryPath(v.CheckpointID)
	content, found := env.ReadFileFromBranch(paths.MetadataBranchName, summaryPath)
	if !found {
		env.T.Fatalf("CheckpointSummary not found at %s", summaryPath)
	}

	var summary checkpoint.CheckpointSummary
	if err := json.Unmarshal([]byte(content), &summary); err != nil {
		env.T.Fatalf("Failed to parse CheckpointSummary: %v\nContent: %s", err, content)
	}

	// Validate checkpoint_id
	if summary.CheckpointID.String() != v.CheckpointID {
		env.T.Errorf("CheckpointSummary.CheckpointID = %q, want %q", summary.CheckpointID, v.CheckpointID)
	}

	// Validate strategy
	if v.Strategy != "" && summary.Strategy != v.Strategy {
		env.T.Errorf("CheckpointSummary.Strategy = %q, want %q", summary.Strategy, v.Strategy)
	}

	// Validate sessions array is populated
	if len(summary.Sessions) == 0 {
		env.T.Error("CheckpointSummary.Sessions should have at least one entry")
	}

	// Validate files_touched
	if len(v.FilesTouched) > 0 {
		touchedSet := make(map[string]bool)
		for _, f := range summary.FilesTouched {
			touchedSet[f] = true
		}
		for _, expected := range v.FilesTouched {
			if !touchedSet[expected] {
				env.T.Errorf("CheckpointSummary.FilesTouched missing %q, got %v", expected, summary.FilesTouched)
			}
		}
	}

	// Validate checkpoints_count
	if v.CheckpointsCount > 0 && summary.CheckpointsCount != v.CheckpointsCount {
		env.T.Errorf("CheckpointSummary.CheckpointsCount = %d, want %d", summary.CheckpointsCount, v.CheckpointsCount)
	}
}

// validateSessionMetadata validates the session-level metadata.json (Metadata).
func (env *TestEnv) validateSessionMetadata(v CheckpointValidation) {
	env.T.Helper()

	metadataPath := SessionMetadataPath(v.CheckpointID)
	content, found := env.ReadFileFromBranch(paths.MetadataBranchName, metadataPath)
	if !found {
		env.T.Fatalf("Session metadata not found at %s", metadataPath)
	}

	var metadata checkpoint.Metadata
	if err := json.Unmarshal([]byte(content), &metadata); err != nil {
		env.T.Fatalf("Failed to parse Metadata: %v\nContent: %s", err, content)
	}

	// Validate checkpoint_id
	if metadata.CheckpointID.String() != v.CheckpointID {
		env.T.Errorf("Metadata.CheckpointID = %q, want %q", metadata.CheckpointID, v.CheckpointID)
	}

	// Validate session_id
	if v.SessionID != "" && metadata.SessionID != v.SessionID {
		env.T.Errorf("Metadata.SessionID = %q, want %q", metadata.SessionID, v.SessionID)
	}

	// Validate strategy
	if v.Strategy != "" && metadata.Strategy != v.Strategy {
		env.T.Errorf("Metadata.Strategy = %q, want %q", metadata.Strategy, v.Strategy)
	}

	// Validate created_at is not zero
	if metadata.CreatedAt.IsZero() {
		env.T.Error("Metadata.CreatedAt should not be zero")
	}

	// Validate files_touched
	if len(v.FilesTouched) > 0 {
		touchedSet := make(map[string]bool)
		for _, f := range metadata.FilesTouched {
			touchedSet[f] = true
		}
		for _, expected := range v.FilesTouched {
			if !touchedSet[expected] {
				env.T.Errorf("Metadata.FilesTouched missing %q, got %v", expected, metadata.FilesTouched)
			}
		}
	}

	// Validate checkpoints_count
	if v.CheckpointsCount > 0 && metadata.CheckpointsCount != v.CheckpointsCount {
		env.T.Errorf("Metadata.CheckpointsCount = %d, want %d", metadata.CheckpointsCount, v.CheckpointsCount)
	}
}

// validateTranscriptJSONL validates that full.jsonl exists and is valid JSON or JSONL.
// It supports both:
// - JSON format (single document, used by OpenCode)
// - JSONL format (one JSON object per line, used by Claude Code)
func (env *TestEnv) validateTranscriptJSONL(checkpointID string, expectedContent []string) {
	env.T.Helper()

	transcriptPath := SessionFilePath(checkpointID, paths.TranscriptFileName)
	content, found := env.ReadFileFromBranch(paths.MetadataBranchName, transcriptPath)
	if !found {
		env.T.Fatalf("Transcript not found at %s", transcriptPath)
	}

	// First try to parse as a single JSON document (OpenCode format)
	var jsonDoc any
	if err := json.Unmarshal([]byte(content), &jsonDoc); err != nil {
		// Fall back to JSONL validation (Claude Code format)
		lines := strings.Split(content, "\n")
		validLines := 0
		for i, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			validLines++
			var obj map[string]any
			if err := json.Unmarshal([]byte(line), &obj); err != nil {
				env.T.Errorf("Transcript line %d is not valid JSON: %v\nLine: %s", i+1, err, line)
			}
		}

		if validLines == 0 {
			env.T.Error("Transcript is empty (no valid JSON content)")
		}
	}
	// else: valid single JSON document — validation passed

	// Validate expected content appears in transcript
	for _, expected := range expectedContent {
		if !strings.Contains(content, expected) {
			env.T.Errorf("Transcript should contain %q", expected)
		}
	}
}

// validateContentHash validates that content_hash.txt matches the SHA256 of the transcript.
func (env *TestEnv) validateContentHash(checkpointID string) {
	env.T.Helper()

	// Read transcript
	transcriptPath := SessionFilePath(checkpointID, paths.TranscriptFileName)
	transcript, found := env.ReadFileFromBranch(paths.MetadataBranchName, transcriptPath)
	if !found {
		env.T.Fatalf("Transcript not found at %s", transcriptPath)
	}

	// Read content hash
	hashPath := SessionFilePath(checkpointID, "content_hash.txt")
	storedHash, found := env.ReadFileFromBranch(paths.MetadataBranchName, hashPath)
	if !found {
		env.T.Fatalf("Content hash not found at %s", hashPath)
	}
	storedHash = strings.TrimSpace(storedHash)

	// Calculate expected hash with sha256: prefix (matches format in committed.go)
	hash := sha256.Sum256([]byte(transcript))
	expectedHash := "sha256:" + hex.EncodeToString(hash[:])

	if storedHash != expectedHash {
		env.T.Errorf("Content hash mismatch:\n  stored:   %s\n  expected: %s", storedHash, expectedHash)
	}
}

// validatePromptContent validates that prompt.txt contains the expected prompts.
func (env *TestEnv) validatePromptContent(checkpointID string, expectedPrompts []string) {
	env.T.Helper()

	promptPath := SessionFilePath(checkpointID, paths.PromptFileName)
	content, found := env.ReadFileFromBranch(paths.MetadataBranchName, promptPath)
	if !found {
		env.T.Fatalf("Prompt file not found at %s", promptPath)
	}

	for _, expected := range expectedPrompts {
		if !strings.Contains(content, expected) {
			env.T.Errorf("Prompt file should contain %q\nContent: %s", expected, content)
		}
	}
}

// SetupBareRemote creates a bare git repository, adds it as "origin" remote to the
// test repo, and pushes the current HEAD. Returns the bare repo path.
// This mirrors the E2E helper in e2e/testutil/repo.go but adapted for TestEnv.
func (env *TestEnv) SetupBareRemote() string {
	env.T.Helper()
	return env.SetupNamedBareRemote("origin")
}

// SetupNamedBareRemote creates a bare git repository with a custom remote name.
// Returns the bare repo path. Use this for checkpoint_remote scenarios that need
// multiple remotes.
func (env *TestEnv) SetupNamedBareRemote(remoteName string) string {
	env.T.Helper()
	bareDir := env.SetupEmptyNamedBareRemote(remoteName)

	// Push HEAD to the remote.
	cmd := exec.CommandContext(env.T.Context(), "git", "push", "--no-verify", "-u", remoteName, "HEAD")
	cmd.Dir = env.RepoDir
	cmd.Env = testutil.GitIsolatedEnv()
	if output, err := cmd.CombinedOutput(); err != nil {
		env.T.Fatalf("failed to push to %s: %v\n%s", remoteName, err, output)
	}

	env.setGitConfigBaseline()

	return bareDir
}

// SetupEmptyNamedBareRemote creates a bare git repository and adds it as a
// remote without pushing a branch. Use this to exercise first-push behavior.
func (env *TestEnv) SetupEmptyNamedBareRemote(remoteName string) string {
	env.T.Helper()

	bareDir := env.T.TempDir()
	if resolved, err := filepath.EvalSymlinks(bareDir); err == nil {
		bareDir = resolved
	}

	// Initialize bare repo
	testutil.RunGit(env.T, bareDir, "init", "--bare")

	// Add as remote
	testutil.RunGit(env.T, env.RepoDir, "remote", "add", remoteName, bareDir)

	env.setGitConfigBaseline()

	return bareDir
}

// CloneFrom clones from a bare repo into a new temp directory and returns a new TestEnv
// pointing at the clone. The clone has its own .entire directory initialized.
// The clone checks out the same branch as the current env's HEAD.
func (env *TestEnv) CloneFrom(bareDir string) *TestEnv {
	env.T.Helper()

	cloneDir := env.T.TempDir()
	if resolved, err := filepath.EvalSymlinks(cloneDir); err == nil {
		cloneDir = resolved
	}

	// Get the current branch name to clone the right branch
	currentBranch := env.GetCurrentBranch()

	// Clone the bare repo, explicitly checking out the right branch.
	// Bare repos may have HEAD pointing to a non-existent default branch
	// when the original was on a feature branch.
	cloneArgs := []string{"clone"}
	if currentBranch != "" {
		cloneArgs = append(cloneArgs, "--branch", currentBranch)
	}
	cloneArgs = append(cloneArgs, bareDir, cloneDir)
	testutil.RunGit(env.T, "", cloneArgs...)

	// Configure git user (clone doesn't inherit local config from the bare repo)
	for _, kv := range [][2]string{
		{"user.name", testAuthorName},
		{"user.email", testAuthorEmail},
		{"commit.gpgsign", "false"},
	} {
		testutil.RunGit(env.T, cloneDir, "config", kv[0], kv[1])
	}

	claudeProjectDir := env.T.TempDir()
	if resolved, err := filepath.EvalSymlinks(claudeProjectDir); err == nil {
		claudeProjectDir = resolved
	}
	openCodeProjectDir := env.T.TempDir()
	if resolved, err := filepath.EvalSymlinks(openCodeProjectDir); err == nil {
		openCodeProjectDir = resolved
	}

	cloneEnv := &TestEnv{
		T:                  env.T,
		RepoDir:            cloneDir,
		ClaudeProjectDir:   claudeProjectDir,
		OpenCodeProjectDir: openCodeProjectDir,
		CheckpointStore:    env.CheckpointStore,
	}

	// Initialize Entire in the clone
	cloneEnv.InitEntire()
	cloneEnv.setGitConfigBaseline()

	return cloneEnv
}

// BranchExistsOnRemote checks if a branch exists on a bare remote by inspecting its refs.
func (env *TestEnv) BranchExistsOnRemote(bareDir, branchName string) bool {
	env.T.Helper()

	cmd := exec.CommandContext(env.T.Context(), "git", "show-ref", "--verify", "--quiet", "refs/heads/"+branchName)
	cmd.Dir = bareDir
	cmd.Env = testutil.GitIsolatedEnv()
	return cmd.Run() == nil
}

// PatchSettings merges extra keys into .entire/settings.json.
func (env *TestEnv) PatchSettings(extra map[string]any) {
	env.T.Helper()

	settingsPath := filepath.Join(env.RepoDir, ".entire", paths.SettingsFileName)
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		env.T.Fatalf("failed to read settings: %v", err)
	}

	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		env.T.Fatalf("failed to parse settings: %v", err)
	}

	for k, v := range extra {
		settings[k] = v
	}

	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		env.T.Fatalf("failed to marshal settings: %v", err)
	}
	out = append(out, '\n')

	if err := os.WriteFile(settingsPath, out, 0o644); err != nil {
		env.T.Fatalf("failed to write settings: %v", err)
	}
}

// GitPush pushes a branch to a remote with --no-verify, bypassing the pre-push
// hook. Use this for setup plumbing (seeding remotes, pushing the user branch)
// where the checkpoint sync should NOT run. To exercise the real hook, use
// GitPushWithHooks. Fails the test on error.
func (env *TestEnv) GitPush(remote, refSpec string) {
	env.T.Helper()

	cmd := exec.CommandContext(env.T.Context(), "git", "push", "--no-verify", remote, refSpec)
	cmd.Dir = env.RepoDir
	cmd.Env = testutil.GitIsolatedEnv()
	if output, err := cmd.CombinedOutput(); err != nil {
		env.T.Fatalf("git push %s %s failed: %v\n%s", remote, refSpec, err, output)
	}
}

// InstallRealPrePushHook writes .git/hooks/pre-push so a plain `git push` (no
// --no-verify) runs the checkpoint sync exactly as git runs it: git invokes the
// hook with the remote name ($1) and URL ($2) as argv and feeds
// "<local-ref> <local-sha> <remote-ref> <remote-sha>" lines on stdin. The hook
// inherits the pushing process's environment, so the checkpoint-store and git
// isolation overrides from GitPushWithHooks propagate into it.
func (env *TestEnv) InstallRealPrePushHook() {
	env.T.Helper()

	hooksDir := filepath.Join(env.RepoDir, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		env.T.Fatalf("failed to create hooks dir: %v", err)
	}
	// Quote the binary path so a temp path containing spaces still execs.
	script := fmt.Sprintf("#!/bin/sh\n%s=1 exec %q hooks git pre-push \"$1\"\n", strategy.PrePushStdinRefsEnv, getTestBinary())
	hookPath := filepath.Join(hooksDir, "pre-push")
	if err := os.WriteFile(hookPath, []byte(script), 0o755); err != nil {
		env.T.Fatalf("failed to write pre-push hook: %v", err)
	}
}

// GitPushWithHooks pushes a branch to a remote WITHOUT --no-verify, so the
// installed pre-push hook (see InstallRealPrePushHook) runs as part of the push.
// This is the real-git path: git feeds the hook realistic stdin refspec lines
// and the remote name/URL argv, so the checkpoint sync happens without any
// explicit RunPrePush. Fails the test on error.
func (env *TestEnv) GitPushWithHooks(remote, refSpec string) {
	env.T.Helper()

	env.InstallRealPrePushHook()

	cmd := execx.NonInteractive(env.T.Context(), "git", "push", remote, refSpec)
	cmd.Dir = env.RepoDir
	cmd.Env = env.cliEnv()
	if output, err := cmd.CombinedOutput(); err != nil {
		env.T.Fatalf("git push (with hooks) %s %s failed: %v\n%s", remote, refSpec, err, output)
	}
}

// RunPrePush runs the pre-push hook via the CLI binary, feeding realistic stdin
// refspec lines for the current branch (see defaultPrePushStdin). This is the
// direct-invocation stand-in for GitPushWithHooks used by tests that don't push
// the user branch. Consistent with other CLI invocations (RunCLI) it uses
// env.cliEnv().
func (env *TestEnv) RunPrePush(remote string) {
	env.T.Helper()
	_ = env.RunPrePushOutput(remote)
}

// RunPrePushWithError runs the pre-push hook and returns any error instead of failing.
func (env *TestEnv) RunPrePushWithError(remote string) error {
	env.T.Helper()
	_, err := env.runPrePush(remote, env.defaultPrePushStdin())
	return err
}

// RunPrePushOutput runs the pre-push hook like RunPrePush and returns its
// combined output, for tests asserting on user-facing hook messages.
func (env *TestEnv) RunPrePushOutput(remote string) string {
	env.T.Helper()
	output, err := env.runPrePush(remote, env.defaultPrePushStdin())
	if err != nil {
		env.T.Fatalf("PrePush failed: %v", err)
	}
	return output
}

func (env *TestEnv) runPrePush(remote, stdin string) (string, error) {
	cmd := exec.CommandContext(env.T.Context(), getTestBinary(), "hooks", "git", "pre-push", remote)
	cmd.Dir = env.RepoDir
	cmd.Env = env.cliEnv()
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}

	output, err := cmd.CombinedOutput()
	env.T.Logf("pre-push output: %s", output)
	if err != nil {
		return string(output), fmt.Errorf("pre-push hook failed: %w", err)
	}
	return string(output), nil
}

// defaultPrePushStdin builds the stdin line git feeds a pre-push hook for the
// current branch: "<local-ref> <local-sha> <remote-ref> <remote-sha>". The
// remote sha is all-zeros (a new branch) since it doesn't change the checkpoint
// sync behavior. Returns "" when HEAD is detached or unresolvable, so callers
// exercise the empty-stdin (no-op) case.
func (env *TestEnv) defaultPrePushStdin() string {
	branch := env.GetCurrentBranch()
	if branch == "" {
		return ""
	}
	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		return ""
	}
	defer repo.Close()
	head, err := repo.Head()
	if err != nil {
		return ""
	}
	ref := "refs/heads/" + branch
	return fmt.Sprintf("%s %s %s %s\n", ref, head.Hash().String(), ref, plumbing.ZeroHash.String())
}

// FetchMetadataBranch fetches the entire/checkpoints/v1 branch from a remote URL.
// Fails the test on error. Use this for clone-and-resume tests that need metadata.
func (env *TestEnv) FetchMetadataBranch(remoteURL string) {
	env.T.Helper()

	branchName := paths.MetadataBranchName
	refSpec := "+refs/heads/" + branchName + ":refs/heads/" + branchName
	cmd := exec.CommandContext(env.T.Context(), "git", "fetch", "--no-tags", remoteURL, refSpec)
	cmd.Dir = env.RepoDir
	cmd.Env = testutil.GitIsolatedEnv()

	output, err := cmd.CombinedOutput()
	if err != nil {
		env.T.Fatalf("fetch metadata branch failed: %v\n%s", err, output)
	}
}

// GetBranchTipParentCount returns the number of parents for the tip commit of a branch.
func (env *TestEnv) GetBranchTipParentCount(branchName string) int {
	env.T.Helper()

	repo, err := gitrepo.OpenPath(env.RepoDir)
	if err != nil {
		env.T.Fatalf("failed to open git repo: %v", err)
	}
	defer repo.Close()

	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	if err != nil {
		env.T.Fatalf("failed to get branch %s: %v", branchName, err)
	}

	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		env.T.Fatalf("failed to get commit for branch %s: %v", branchName, err)
	}

	return len(commit.ParentHashes)
}

func findModuleRoot() string {
	// Start from this source file's location and walk up to find go.mod
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		panic("failed to get current file path via runtime.Caller")
	}
	dir := filepath.Dir(thisFile)

	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			panic("could not find go.mod starting from " + thisFile)
		}
		dir = parent
	}
}

// legacyShadowBranchShape matches the per-session shadow branches older CLIs
// wrote: entire/<commit[:7+]>-<worktreeHash[:6]>.
var legacyShadowBranchShape = regexp.MustCompile(`^entire/[0-9a-fA-F]{7,}-[0-9a-fA-F]{6}$`)

// LegacyShadowBranches returns the local branches shaped like the shadow
// branches older CLIs wrote. Current CLIs never create them.
func (env *TestEnv) LegacyShadowBranches() []string {
	env.T.Helper()
	var out []string
	for _, b := range env.ListBranchesWithPrefix("entire/") {
		if legacyShadowBranchShape.MatchString(b) {
			out = append(out, b)
		}
	}
	return out
}

// AssertNoShadowBranches fails if any legacy-shaped shadow branch exists: the
// CLI writes no git objects at turn end.
func (env *TestEnv) AssertNoShadowBranches() {
	env.T.Helper()
	if branches := env.LegacyShadowBranches(); len(branches) > 0 {
		env.T.Errorf("no shadow branch should exist, found %v", branches)
	}
}

// AssertTurnEndRecorded verifies that a session recorded a turn-end step in
// session state: StepCount > 0, every file in FilesTouched, and a content hash
// recorded for each file (TouchedFileHashes) that equals the worktree blob
// (`git hash-object`), or "" for a file the turn deleted.
// Returns the loaded state for further checks.
func (env *TestEnv) AssertTurnEndRecorded(sessionID string, files ...string) *strategy.SessionState {
	env.T.Helper()
	state, err := env.GetSessionState(sessionID)
	if err != nil {
		env.T.Fatalf("GetSessionState(%s) failed: %v", sessionID, err)
	}
	if state == nil {
		env.T.Fatalf("session state %s should exist after turn end", sessionID)
	}
	if state.StepCount <= 0 {
		env.T.Errorf("session %s StepCount = %d, want > 0 after a turn end with file changes", sessionID, state.StepCount)
	}
	for _, f := range files {
		if !slices.Contains(state.FilesTouched, f) {
			env.T.Errorf("session %s FilesTouched = %v, want it to contain %q", sessionID, state.FilesTouched, f)
		}
		recorded, ok := state.TouchedFileHashes[f]
		switch {
		case !ok:
			env.T.Errorf("session %s TouchedFileHashes = %v, want an entry for %q", sessionID, state.TouchedFileHashes, f)
		case !env.FileExists(f):
			if recorded != "" {
				env.T.Errorf("session %s recorded hash %q for %q, want a recorded deletion (\"\")", sessionID, recorded, f)
			}
		default:
			if want := strings.TrimSpace(testutil.RunGit(env.T, env.RepoDir, "hash-object", "--", f)); recorded != want {
				env.T.Errorf("session %s recorded hash %q for %q, want the worktree blob %q", sessionID, recorded, f, want)
			}
		}
	}
	env.AssertNoShadowBranches()
	return state
}

// commitMsgFile is where a commit's message is staged for the hooks: in the
// git dir, which in a linked worktree is not RepoDir/.git (a file there).
func (env *TestEnv) commitMsgFile() string {
	env.T.Helper()
	return filepath.Join(strings.TrimSpace(testutil.RunGit(env.T, env.RepoDir, "rev-parse", "--absolute-git-dir")), "COMMIT_EDITMSG")
}
