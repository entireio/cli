package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/spf13/cobra"
)

const resumeTestStrategy = "manual-commit"

type recordingResumeAgent struct {
	sessionDir         string
	outsidePath        string
	getSessionDirCalls int
	resolvedSessionIDs []string
	writtenSessionIDs  []string
	writtenSession     *agent.AgentSession
}

var _ agent.Agent = (*recordingResumeAgent)(nil)

func (a *recordingResumeAgent) Name() types.AgentName                          { return "recording-resume" }
func (a *recordingResumeAgent) Type() types.AgentType                          { return "recording-resume" }
func (a *recordingResumeAgent) Description() string                            { return "recording resume agent" }
func (a *recordingResumeAgent) DetectPresence(_ context.Context) (bool, error) { return true, nil }
func (a *recordingResumeAgent) ProtectedDirs() []string                        { return nil }
func (a *recordingResumeAgent) ReadTranscript(string) ([]byte, error)          { return nil, nil }
func (a *recordingResumeAgent) ChunkTranscript(_ context.Context, content []byte, _ int) ([][]byte, error) {
	return [][]byte{content}, nil
}
func (a *recordingResumeAgent) ReassembleTranscript(chunks [][]byte) ([]byte, error) {
	var out []byte
	for _, chunk := range chunks {
		out = append(out, chunk...)
	}
	return out, nil
}
func (a *recordingResumeAgent) GetSessionID(*agent.HookInput) string { return "" }
func (a *recordingResumeAgent) GetSessionDir(string) (string, error) {
	a.getSessionDirCalls++
	return a.sessionDir, nil
}
func (a *recordingResumeAgent) ResolveSessionFile(sessionDir, sessionID string) string {
	a.resolvedSessionIDs = append(a.resolvedSessionIDs, sessionID)
	if sessionID == ".. " && a.outsidePath != "" {
		return filepath.Join(sessionDir, sessionID, "transcript.jsonl")
	}
	return filepath.Join(sessionDir, sessionID+".jsonl")
}
func (a *recordingResumeAgent) ReadSession(*agent.HookInput) (*agent.AgentSession, error) {
	return nil, nil //nolint:nilnil // Not used by this test agent.
}
func (a *recordingResumeAgent) WriteSession(_ context.Context, session *agent.AgentSession) error {
	a.writtenSessionIDs = append(a.writtenSessionIDs, session.SessionID)
	a.writtenSession = session
	if session.SessionID == ".. " && a.outsidePath != "" {
		return os.WriteFile(a.outsidePath, session.NativeData, 0o600)
	}
	return nil
}
func (a *recordingResumeAgent) FormatResumeCommand(sessionID string) string {
	return "recording resume " + sessionID
}

func TestFirstLine(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "single line",
			input:    "hello world",
			expected: "hello world",
		},
		{
			name:     "multiple lines",
			input:    "first line\nsecond line\nthird line",
			expected: "first line",
		},
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "only newline",
			input:    "\n",
			expected: "",
		},
		{
			name:     "newline at start",
			input:    "\nfirst line",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := firstLine(tt.input)
			if result != tt.expected {
				t.Errorf("firstLine(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

// setupResumeTestRepo creates a test repository with an initial commit and optional feature branch.
// Returns the repository, worktree, and commit hash. The caller should use t.Chdir(tmpDir).
func setupResumeTestRepo(t *testing.T, tmpDir string, createFeatureBranch bool) (*git.Repository, *git.Worktree, plumbing.Hash) {
	t.Helper()

	testutil.InitRepo(t, tmpDir)
	repo, err := git.PlainOpen(tmpDir)
	if err != nil {
		t.Fatalf("Failed to open repo: %v", err)
	}

	w, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Failed to get worktree: %v", err)
	}

	testFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(testFile, []byte("test content"), 0o644); err != nil {
		t.Fatalf("Failed to write test file: %v", err)
	}
	if _, err := w.Add("test.txt"); err != nil {
		t.Fatalf("Failed to add test file: %v", err)
	}

	commit, err := w.Commit("initial commit", &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Test User",
			Email: "test@example.com",
		},
	})
	if err != nil {
		t.Fatalf("Failed to create initial commit: %v", err)
	}

	if createFeatureBranch {
		featureRef := plumbing.NewHashReference(plumbing.NewBranchReferenceName("feature"), commit)
		if err := repo.Storer.SetReference(featureRef); err != nil {
			t.Fatalf("Failed to create feature branch: %v", err)
		}
	}

	// Ensure entire/checkpoints/v1 branch exists
	if err := strategy.EnsurePrimaryRef(t.Context(), repo); err != nil {
		t.Fatalf("Failed to create metadata branch: %v", err)
	}

	return repo, w, commit
}

func cleanupResumeTestRepo(t *testing.T, repo *git.Repository, dir string) {
	t.Helper()

	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("resolve test repo path: %v", err)
	}
	t.Cleanup(func() {
		_ = repo.Close()
		osroot.Forget(filepath.Join(resolved, ".entire"))
		osroot.Forget(filepath.Join(resolved, ".git"))
		osroot.Forget(resolved)
	})
}

func TestBranchExistsLocally(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	setupResumeTestRepo(t, tmpDir, true)

	t.Run("returns true for existing branch", func(t *testing.T) {
		exists, err := BranchExistsLocally(context.Background(), "feature")
		if err != nil {
			t.Fatalf("BranchExistsLocally() error = %v", err)
		}
		if !exists {
			t.Error("BranchExistsLocally() = false, want true for existing branch")
		}
	})

	t.Run("returns false for nonexistent branch", func(t *testing.T) {
		exists, err := BranchExistsLocally(context.Background(), "nonexistent")
		if err != nil {
			t.Fatalf("BranchExistsLocally() error = %v", err)
		}
		if exists {
			t.Error("BranchExistsLocally() = true, want false for nonexistent branch")
		}
	})
}

func TestCheckoutBranch(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	setupResumeTestRepo(t, tmpDir, true)

	t.Run("successfully checks out existing branch", func(t *testing.T) {
		err := CheckoutBranch(context.Background(), "feature")
		if err != nil {
			t.Fatalf("CheckoutBranch() error = %v", err)
		}

		// Verify we're on the feature branch
		branch, err := GetCurrentBranch(context.Background())
		if err != nil {
			t.Fatalf("GetCurrentBranch() error = %v", err)
		}
		if branch != "feature" {
			t.Errorf("After CheckoutBranch(), current branch = %q, want %q", branch, "feature")
		}
	})

	t.Run("returns error for nonexistent branch", func(t *testing.T) {
		err := CheckoutBranch(context.Background(), "nonexistent")
		if err == nil {
			t.Error("CheckoutBranch() expected error for nonexistent branch, got nil")
		}
	})

	// A leading dash was the only shape the old guard caught. `git checkout`
	// reads several others, and the ref reaches here from `entire resume
	// <branch>` and from a trail's branch field.
	// Not "@{-1}": `check-ref-format --branch` resolves it to the previous
	// branch and reports it valid, which is git's own feature rather than
	// something this guard should override.
	for _, ref := range []string{"-b evil", "..", "feature/../../etc", "feature\nmore"} {
		t.Run("rejects "+strconv.Quote(ref), func(t *testing.T) {
			err := CheckoutBranch(context.Background(), ref)
			if err == nil {
				t.Fatalf("CheckoutBranch(%q) should be rejected, got nil", ref)
			}
			if !strings.Contains(err.Error(), "invalid branch name") {
				t.Errorf("CheckoutBranch(%q) error = %q, want error containing 'invalid branch name'", ref, err.Error())
			}
		})
	}

	// Validation cannot catch this one, and no amount of tightening it would:
	// a filename is very often a legal branch name, so `check-ref-format
	// --branch test.txt` exits 0. Without a trailing `--`, git falls back to
	// reading the argument as a PATHSPEC, restores the file from the index, and
	// exits 0 — the user's edits gone, reported as a successful checkout.
	t.Run("a filename is not silently treated as a pathspec", func(t *testing.T) {
		if err := CheckoutBranch(context.Background(), "feature"); err != nil {
			t.Fatalf("setup checkout: %v", err)
		}
		const edited = "edited, must survive\n"
		if err := os.WriteFile(filepath.Join(tmpDir, "test.txt"), []byte(edited), 0o600); err != nil {
			t.Fatal(err)
		}

		err := CheckoutBranch(context.Background(), "test.txt")
		if err == nil {
			t.Error("CheckoutBranch(\"test.txt\") = nil; a file that is not a ref must not report success")
		}

		got, readErr := os.ReadFile(filepath.Join(tmpDir, "test.txt"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(got) != edited {
			t.Errorf("test.txt = %q, want the uncommitted edit intact; git restored it from the index", got)
		}
	})
}

func TestCheckoutBranch_RefusesToOverwriteIgnoredFile(t *testing.T) {
	repoDir := t.TempDir()
	t.Chdir(repoDir)

	testutil.InitRepo(t, repoDir)
	testutil.WriteFile(t, repoDir, ".gitignore", "local-only.env\n")
	testutil.WriteFile(t, repoDir, "README.md", "source branch\n")
	testutil.GitAdd(t, repoDir, ".gitignore", "README.md")
	testutil.GitCommit(t, repoDir, "source branch")
	sourceBranch := strings.TrimSpace(testutil.RunGit(t, repoDir, "branch", "--show-current"))

	testutil.GitCheckoutNewBranch(t, repoDir, "target")
	testutil.WriteFile(t, repoDir, "local-only.env", "tracked target content\n")
	testutil.GitAddForce(t, repoDir, "local-only.env")
	testutil.GitCommit(t, repoDir, "track ignored file on target")
	testutil.RunGit(t, repoDir, "checkout", sourceBranch)

	const localContent = "local credentials must survive\n"
	testutil.WriteFile(t, repoDir, "local-only.env", localContent)
	dirty, err := HasUncommittedChanges(context.Background())
	if err != nil {
		t.Fatalf("HasUncommittedChanges() error = %v", err)
	}
	if dirty {
		t.Fatal("HasUncommittedChanges() = true, want ignored file to remain eligible for resume")
	}

	if err := CheckoutBranch(context.Background(), "target"); err == nil {
		t.Fatal("CheckoutBranch() = nil, want checkout to refuse overwriting ignored file")
	}
	if branch := strings.TrimSpace(testutil.RunGit(t, repoDir, "branch", "--show-current")); branch != sourceBranch {
		t.Errorf("current branch = %q, want %q after refused checkout", branch, sourceBranch)
	}
	content, err := os.ReadFile(filepath.Join(repoDir, "local-only.env"))
	if err != nil {
		t.Fatalf("read ignored file: %v", err)
	}
	if string(content) != localContent {
		t.Errorf("ignored file content = %q, want %q", content, localContent)
	}
}

func TestResumeFromCurrentBranch_NoCheckpoint(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	// Initialize repo with initial commit (no checkpoint trailer)
	setupResumeTestRepo(t, tmpDir, false)

	// Run resumeFromCurrentBranch - should not error, just report no checkpoint found
	err := resumeFromCurrentBranch(context.Background(), io.Discard, io.Discard, "master", false)
	if err != nil {
		t.Errorf("resumeFromCurrentBranch() returned error for commit without checkpoint: %v", err)
	}
}

func TestRunResume_AlreadyOnBranch(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	// Set up a fake Claude project directory for testing
	claudeDir := filepath.Join(tmpDir, "claude-projects")
	t.Setenv("ENTIRE_TEST_CLAUDE_PROJECT_DIR", claudeDir)

	_, w, _ := setupResumeTestRepo(t, tmpDir, true)

	// Checkout feature branch
	if err := w.Checkout(&git.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName("feature"),
	}); err != nil {
		t.Fatalf("Failed to checkout feature branch: %v", err)
	}

	// Run resume on the branch we're already on - should skip checkout
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := runResume(context.Background(), cmd, "feature", false)
	// Should not error (no session, but shouldn't error)
	if err != nil {
		t.Errorf("runResume() returned error when already on branch: %v", err)
	}
}

func TestRunResume_BranchDoesNotExist(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	setupResumeTestRepo(t, tmpDir, false)

	// Run resume on a branch that doesn't exist
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := runResume(context.Background(), cmd, "nonexistent", false)
	if err == nil {
		t.Error("runResume() expected error for nonexistent branch, got nil")
	}
}

func TestRunResume_UncommittedChanges(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	setupResumeTestRepo(t, tmpDir, true)

	// Make uncommitted changes
	testFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(testFile, []byte("uncommitted modification"), 0o644); err != nil {
		t.Fatalf("Failed to modify test file: %v", err)
	}

	// Run resume - should fail due to uncommitted changes
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := runResume(context.Background(), cmd, "feature", false)
	if err == nil {
		t.Error("runResume() expected error for uncommitted changes, got nil")
	}
}

// createCheckpointOnMetadataBranch creates a checkpoint on the entire/checkpoints/v1 branch
// with a default checkpoint ID ("abc123def456") and default timestamp.
func createCheckpointOnMetadataBranch(t *testing.T, repo *git.Repository, sessionID string) id.CheckpointID {
	t.Helper()
	return createCheckpointOnMetadataBranchFull(t, repo, sessionID, id.MustCheckpointID("abc123def456"), time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
}

// createCheckpointOnMetadataBranchFull creates a checkpoint on the entire/checkpoints/v1 branch
// with a caller-specified checkpoint ID and timestamp.
func createCheckpointOnMetadataBranchFull(t *testing.T, repo *git.Repository, sessionID string, checkpointID id.CheckpointID, createdAt time.Time) id.CheckpointID {
	t.Helper()

	// Get existing metadata branch or create it
	if err := strategy.EnsurePrimaryRef(t.Context(), repo); err != nil {
		t.Fatalf("Failed to ensure metadata branch: %v", err)
	}

	refName := plumbing.NewBranchReferenceName(paths.MetadataBranchName)
	ref, err := repo.Reference(refName, true)
	if err != nil {
		t.Fatalf("Failed to get metadata branch ref: %v", err)
	}

	parentCommit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		t.Fatalf("Failed to get parent commit: %v", err)
	}

	// Create metadata content
	metadataJSON := fmt.Sprintf(`{
  "checkpoint_id": %q,
  "session_id": %q,
  "created_at": %q
}`, checkpointID.String(), sessionID, createdAt.Format(time.RFC3339))

	// Create blob for metadata
	blob := repo.Storer.NewEncodedObject()
	blob.SetType(plumbing.BlobObject)
	writer, err := blob.Writer()
	if err != nil {
		t.Fatalf("Failed to create blob writer: %v", err)
	}
	if _, err := writer.Write([]byte(metadataJSON)); err != nil {
		t.Fatalf("Failed to write blob: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Failed to close writer: %v", err)
	}
	metadataBlobHash, err := repo.Storer.SetEncodedObject(blob)
	if err != nil {
		t.Fatalf("Failed to store blob: %v", err)
	}

	// Create session log blob
	logBlob := repo.Storer.NewEncodedObject()
	logBlob.SetType(plumbing.BlobObject)
	logWriter, err := logBlob.Writer()
	if err != nil {
		t.Fatalf("Failed to create log blob writer: %v", err)
	}
	if _, err := logWriter.Write([]byte(`{"type":"test"}`)); err != nil {
		t.Fatalf("Failed to write log blob: %v", err)
	}
	if err := logWriter.Close(); err != nil {
		t.Fatalf("Failed to close log writer: %v", err)
	}
	logBlobHash, err := repo.Storer.SetEncodedObject(logBlob)
	if err != nil {
		t.Fatalf("Failed to store log blob: %v", err)
	}

	// Build tree structure: <id[:2]>/<id[2:]>/metadata.json
	shardedPath := checkpointID.Path()
	checkpointIDStr := checkpointID.String()

	// Create checkpoint tree with metadata and transcript files
	// Entries must be sorted alphabetically
	checkpointTree := object.Tree{
		Entries: []object.TreeEntry{
			{Name: paths.TranscriptFileName, Mode: filemode.Regular, Hash: logBlobHash},
			{Name: paths.MetadataFileName, Mode: filemode.Regular, Hash: metadataBlobHash},
		},
	}
	checkpointTreeObj := repo.Storer.NewEncodedObject()
	if err := checkpointTree.Encode(checkpointTreeObj); err != nil {
		t.Fatalf("Failed to encode checkpoint tree: %v", err)
	}
	checkpointTreeHash, err := repo.Storer.SetEncodedObject(checkpointTreeObj)
	if err != nil {
		t.Fatalf("Failed to store checkpoint tree: %v", err)
	}

	// Create inner shard tree (id[2:])
	innerTree := object.Tree{
		Entries: []object.TreeEntry{
			{Name: checkpointIDStr[2:], Mode: filemode.Dir, Hash: checkpointTreeHash},
		},
	}
	innerTreeObj := repo.Storer.NewEncodedObject()
	if err := innerTree.Encode(innerTreeObj); err != nil {
		t.Fatalf("Failed to encode inner tree: %v", err)
	}
	innerTreeHash, err := repo.Storer.SetEncodedObject(innerTreeObj)
	if err != nil {
		t.Fatalf("Failed to store inner tree: %v", err)
	}

	// Get existing tree entries from parent
	parentTree, err := parentCommit.Tree()
	if err != nil {
		t.Fatalf("Failed to get parent tree: %v", err)
	}

	// Build new root tree with shard bucket
	var rootEntries []object.TreeEntry
	for _, entry := range parentTree.Entries {
		if entry.Name != shardedPath[:2] {
			rootEntries = append(rootEntries, entry)
		}
	}
	rootEntries = append(rootEntries, object.TreeEntry{
		Name: checkpointIDStr[:2],
		Mode: filemode.Dir,
		Hash: innerTreeHash,
	})

	rootTree := object.Tree{Entries: rootEntries}
	rootTreeObj := repo.Storer.NewEncodedObject()
	if err := rootTree.Encode(rootTreeObj); err != nil {
		t.Fatalf("Failed to encode root tree: %v", err)
	}
	rootTreeHash, err := repo.Storer.SetEncodedObject(rootTreeObj)
	if err != nil {
		t.Fatalf("Failed to store root tree: %v", err)
	}

	// Create commit on metadata branch
	commit := &object.Commit{
		Author: object.Signature{
			Name:  "Test",
			Email: "test@example.com",
			When:  parentCommit.Author.When,
		},
		Committer: object.Signature{
			Name:  "Test",
			Email: "test@example.com",
			When:  parentCommit.Author.When,
		},
		Message:      "Add checkpoint metadata",
		TreeHash:     rootTreeHash,
		ParentHashes: []plumbing.Hash{parentCommit.Hash},
	}
	commitObj := repo.Storer.NewEncodedObject()
	if err := commit.Encode(commitObj); err != nil {
		t.Fatalf("Failed to encode commit: %v", err)
	}
	commitHash, err := repo.Storer.SetEncodedObject(commitObj)
	if err != nil {
		t.Fatalf("Failed to store commit: %v", err)
	}

	// Update metadata branch ref
	newRef := plumbing.NewHashReference(refName, commitHash)
	if err := repo.Storer.SetReference(newRef); err != nil {
		t.Fatalf("Failed to update metadata branch: %v", err)
	}

	return checkpointID
}

func writeCommittedResumeCheckpoint(t *testing.T, repo *git.Repository, checkpointID id.CheckpointID, sessionID string, createdAt time.Time) {
	t.Helper()

	writeCommittedResumeCheckpointWithAgent(t, repo, checkpointID, sessionID, createdAt, agent.AgentTypeClaudeCode)
}

func writeCommittedResumeCheckpointWithAgent(
	t *testing.T,
	repo *git.Repository,
	checkpointID id.CheckpointID,
	sessionID string,
	createdAt time.Time,
	agentType types.AgentType,
) {
	t.Helper()

	rawTranscript := []byte(`{"type":"user","message":{"content":[{"type":"text","text":"resume"}]}}` + "\n")
	writeCommittedResumeCheckpointWithTranscript(t, repo, checkpointID, sessionID, createdAt, agentType, rawTranscript)
}

func writeCommittedResumeCheckpointWithTranscript(
	t *testing.T,
	repo *git.Repository,
	checkpointID id.CheckpointID,
	sessionID string,
	createdAt time.Time,
	agentType types.AgentType,
	rawTranscript []byte,
) {
	t.Helper()

	if err := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs()).Write(context.Background(), checkpoint.Session{
		CheckpointID: checkpointID,
		SessionID:    sessionID,
		CreatedAt:    createdAt,
		Strategy:     resumeTestStrategy,
		Transcript:   redact.AlreadyRedacted(rawTranscript),
		Prompts:      []string{"resume prompt"},
		Agent:        agentType,
		AuthorName:   "Test",
		AuthorEmail:  "test@example.com",
	}); err != nil {
		t.Fatalf("WriteCommitted(%s): %v", sessionID, err)
	}
}

func tamperResumeCheckpointSessionID(t *testing.T, repo *git.Repository, checkpointID id.CheckpointID, sessionIndex int, sessionID string) {
	t.Helper()

	refName := checkpoint.DefaultV1Refs().Primary
	ref, err := repo.Reference(refName, true)
	if err != nil {
		t.Fatalf("read checkpoint ref: %v", err)
	}
	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		t.Fatalf("read checkpoint commit: %v", err)
	}
	tree, err := commit.Tree()
	if err != nil {
		t.Fatalf("read checkpoint tree: %v", err)
	}
	metadataPath := checkpointID.Path() + "/" + strconv.Itoa(sessionIndex) + "/" + paths.MetadataFileName
	file, err := tree.File(metadataPath)
	if err != nil {
		t.Fatalf("read session metadata: %v", err)
	}
	raw, err := file.Contents()
	if err != nil {
		t.Fatalf("read session metadata content: %v", err)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
		t.Fatalf("decode session metadata: %v", err)
	}
	metadata["session_id"] = sessionID
	edited, err := json.Marshal(metadata)
	if err != nil {
		t.Fatalf("encode session metadata: %v", err)
	}
	blobHash, err := checkpoint.CreateBlobFromContent(repo, edited)
	if err != nil {
		t.Fatalf("write session metadata blob: %v", err)
	}
	newTree, err := checkpoint.ApplyTreeChanges(t.Context(), repo, tree.Hash, []checkpoint.TreeChange{{
		Path: metadataPath,
		Entry: &object.TreeEntry{
			Name: metadataPath,
			Mode: filemode.Regular,
			Hash: blobHash,
		},
	}})
	if err != nil {
		t.Fatalf("replace session metadata: %v", err)
	}
	commitHash, err := checkpoint.CreateCommit(t.Context(), repo, newTree, ref.Hash(), "test: tamper session metadata", "Test", "test@example.com")
	if err != nil {
		t.Fatalf("commit session metadata: %v", err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(refName, commitHash)); err != nil {
		t.Fatalf("update checkpoint ref: %v", err)
	}
}

// TestResolveLatestCheckpoint verifies that resolveLatestCheckpoint returns the
// checkpoint with the newest CreatedAt, regardless of trailer order.
func TestResolveLatestCheckpoint(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)

	// Create checkpoints with different timestamps.
	// Simulate git CLI squash merge order: newest first in the commit message.
	t1 := time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC) // oldest
	t2 := time.Date(2025, 1, 1, 11, 0, 0, 0, time.UTC)
	t3 := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC) // newest

	cpID1 := id.MustCheckpointID("aaa111bbb222")
	cpID2 := id.MustCheckpointID("ccc333ddd444")
	cpID3 := id.MustCheckpointID("eee555fff666")
	writeCommittedResumeCheckpoint(t, repo, cpID1, "session-oldest", t1)
	writeCommittedResumeCheckpoint(t, repo, cpID2, "session-middle", t2)
	writeCommittedResumeCheckpoint(t, repo, cpID3, "session-newest", t3)

	// Pass checkpoint IDs in reverse chronological order (newest first),
	// simulating git CLI squash merge trailer order.
	reverseOrderIDs := []id.CheckpointID{cpID3, cpID2, cpID1}
	reader := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	latest, found, err := resolveLatestCheckpoint(context.Background(), reader, reverseOrderIDs)
	if err != nil {
		t.Fatalf("resolveLatestCheckpoint() error = %v", err)
	}
	if !found {
		t.Fatal("resolveLatestCheckpoint() found = false")
	}

	// Should return the newest checkpoint regardless of input order
	if latest.CheckpointID.String() != cpID3.String() {
		t.Errorf("resolveLatestCheckpoint() = %s, want newest %s", latest.CheckpointID, cpID3)
	}

	// Also verify with chronological order
	chronologicalIDs := []id.CheckpointID{cpID1, cpID2, cpID3}
	latest2, found, err := resolveLatestCheckpoint(context.Background(), reader, chronologicalIDs)
	if err != nil {
		t.Fatalf("resolveLatestCheckpoint() error = %v", err)
	}
	if !found {
		t.Fatal("resolveLatestCheckpoint() found = false")
	}
	if latest2.CheckpointID.String() != cpID3.String() {
		t.Errorf("resolveLatestCheckpoint() = %s, want newest %s", latest2.CheckpointID, cpID3)
	}
}

func TestResolveLatestCheckpointUsesCheckpointInfoReader(t *testing.T) {
	t.Parallel()

	oldID := id.MustCheckpointID("aaa111bbb222")
	newID := id.MustCheckpointID("ccc333ddd444")
	reader := &resumeCheckpointInfoReaderStub{
		summaries: map[id.CheckpointID]*checkpoint.CheckpointSummary{
			oldID: {Sessions: []checkpoint.SessionFilePaths{{Metadata: "old"}}},
			newID: {Sessions: []checkpoint.SessionFilePaths{{Metadata: "new"}}},
		},
		metadata: map[id.CheckpointID][]checkpoint.Metadata{
			oldID: {{
				SessionID: "old-session",
				CreatedAt: time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC),
			}},
			newID: {{
				SessionID: "new-session",
				CreatedAt: time.Date(2025, 1, 1, 11, 0, 0, 0, time.UTC),
			}},
		},
	}

	latest, found, err := resolveLatestCheckpoint(context.Background(), reader, []id.CheckpointID{oldID, newID})
	if err != nil {
		t.Fatalf("resolveLatestCheckpoint() error = %v", err)
	}
	if !found {
		t.Fatal("resolveLatestCheckpoint() found = false")
	}
	if latest.CheckpointID != newID {
		t.Errorf("resolveLatestCheckpoint() = %s, want %s", latest.CheckpointID, newID)
	}
}

func TestResolveLatestCheckpointReturnsErrorWhenAnyCheckpointCannotBeRead(t *testing.T) {
	t.Parallel()

	missingID := id.MustCheckpointID("aaa111bbb222")
	newID := id.MustCheckpointID("ccc333ddd444")
	reader := &resumeCheckpointInfoReaderStub{
		summaries: map[id.CheckpointID]*checkpoint.CheckpointSummary{
			newID: {Sessions: []checkpoint.SessionFilePaths{{Metadata: "new"}}},
		},
		metadata: map[id.CheckpointID][]checkpoint.Metadata{
			newID: {{
				SessionID: "new-session",
				CreatedAt: time.Date(2025, 1, 1, 11, 0, 0, 0, time.UTC),
			}},
		},
	}

	_, found, err := resolveLatestCheckpoint(context.Background(), reader, []id.CheckpointID{missingID, newID})
	if err == nil {
		t.Fatal("resolveLatestCheckpoint() error = nil, want read error")
	}
	if found {
		t.Fatal("resolveLatestCheckpoint() found = true")
	}
	if !errors.Is(err, checkpoint.ErrCheckpointNotFound) {
		t.Fatalf("resolveLatestCheckpoint() error = %v, want checkpoint not found", err)
	}
}

type resumeCheckpointInfoReaderStub struct {
	summaries map[id.CheckpointID]*checkpoint.CheckpointSummary
	metadata  map[id.CheckpointID][]checkpoint.Metadata
}

func (r *resumeCheckpointInfoReaderStub) Read(_ context.Context, checkpointID id.CheckpointID) (*checkpoint.CheckpointSummary, error) {
	return r.summaries[checkpointID], nil
}

func (r *resumeCheckpointInfoReaderStub) List(context.Context) ([]checkpoint.CheckpointInfo, error) {
	return nil, nil
}

func (r *resumeCheckpointInfoReaderStub) ReadSessionContent(_ context.Context, _ id.CheckpointID, _ int) (*checkpoint.SessionContent, error) {
	return nil, checkpoint.ErrCheckpointNotFound
}

func (r *resumeCheckpointInfoReaderStub) ReadSessionMetadata(_ context.Context, checkpointID id.CheckpointID, sessionIndex int) (*checkpoint.Metadata, error) {
	sessions := r.metadata[checkpointID]
	if sessionIndex < 0 || sessionIndex >= len(sessions) {
		return nil, checkpoint.ErrCheckpointNotFound
	}
	return &sessions[sessionIndex], nil
}

func (r *resumeCheckpointInfoReaderStub) ReadSessionsMetadata(_ context.Context, checkpointID id.CheckpointID) ([]checkpoint.SessionMetadataResult, error) {
	sessions := r.metadata[checkpointID]
	results := make([]checkpoint.SessionMetadataResult, len(sessions))
	for i := range sessions {
		results[i].Metadata = &sessions[i]
	}
	return results, nil
}

func TestReadCheckpointInfoFromStoreUsesLatestSessionMetadata(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)
	store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	cpID := id.MustCheckpointID("112233445566")
	ctx := context.Background()
	oldCreatedAt := time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC)
	latestCreatedAt := time.Date(2025, 1, 1, 11, 0, 0, 0, time.UTC)

	sessions := []struct {
		sessionID string
		createdAt time.Time
		agent     types.AgentType
	}{
		{
			sessionID: "session-old",
			createdAt: oldCreatedAt,
			agent:     agent.AgentTypeClaudeCode,
		},
		{
			sessionID: "session-latest",
			createdAt: latestCreatedAt,
			agent:     agent.AgentTypeCursor,
		},
	}
	for _, session := range sessions {
		if err := store.Write(ctx, checkpoint.Session{
			CheckpointID: cpID,
			SessionID:    session.sessionID,
			CreatedAt:    session.createdAt,
			Strategy:     "manual-commit",
			Transcript:   redact.AlreadyRedacted([]byte(`{"type":"test"}` + "\n")),
			Prompts:      []string{"prompt for " + session.sessionID},
			AuthorName:   "Test",
			AuthorEmail:  "test@example.com",
			Agent:        session.agent,
		}); err != nil {
			t.Fatalf("WriteCommitted(%s) error = %v", session.sessionID, err)
		}
	}

	info, err := readCheckpointInfoFromStore(ctx, store, cpID)
	if err != nil {
		t.Fatalf("readCheckpointInfoFromStore() error = %v", err)
	}
	if info.SessionID != "session-latest" {
		t.Errorf("SessionID = %q, want latest session", info.SessionID)
	}
	if !info.CreatedAt.Equal(latestCreatedAt) {
		t.Errorf("CreatedAt = %s, want %s", info.CreatedAt, latestCreatedAt)
	}
	if info.Agent != agent.AgentTypeCursor {
		t.Errorf("Agent = %q, want %q", info.Agent, agent.AgentTypeCursor)
	}
	if len(info.SessionIDs) != 2 || info.SessionIDs[0] != "session-old" || info.SessionIDs[1] != "session-latest" {
		t.Errorf("SessionIDs = %#v, want [session-old session-latest]", info.SessionIDs)
	}
}

func TestResolveLatestCheckpointUsesV1Checkpoint(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)

	targetID := id.MustCheckpointID("aa11bb22cc33")
	writeCommittedResumeCheckpoint(t, repo, targetID, "session-v1-target", time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))

	store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())

	latest, found, err := resolveLatestCheckpoint(context.Background(), store, []id.CheckpointID{targetID})
	if err != nil {
		t.Fatalf("resolveLatestCheckpoint() error = %v", err)
	}
	if !found {
		t.Fatal("resolveLatestCheckpoint() found = false")
	}
	if latest.CheckpointID != targetID {
		t.Errorf("resolveLatestCheckpoint() = %s, want %s", latest.CheckpointID, targetID)
	}
}

func TestFindCheckpointInHistory_MultipleCheckpoints(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, w, _ := setupResumeTestRepo(t, tmpDir, false)

	// Create a commit that simulates a squash merge with multiple checkpoint trailers
	testFile := filepath.Join(tmpDir, "squash.txt")
	if err := os.WriteFile(testFile, []byte("squash content"), 0o644); err != nil {
		t.Fatalf("Failed to write file: %v", err)
	}
	if _, err := w.Add("squash.txt"); err != nil {
		t.Fatalf("Failed to add file: %v", err)
	}

	squashMsg := "Soph/test branch (#2)\n* random_letter script\n\nEntire-Checkpoint: 0aa0814d9839\n\n* random color\n\nEntire-Checkpoint: 33fb587b6fbb\n"
	_, err := w.Commit(squashMsg, &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Test User",
			Email: "test@example.com",
		},
	})
	if err != nil {
		t.Fatalf("Failed to create squash commit: %v", err)
	}

	head, err := repo.Head()
	if err != nil {
		t.Fatalf("Failed to get HEAD: %v", err)
	}
	headCommit, err := repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatalf("Failed to get HEAD commit: %v", err)
	}

	result := findCheckpointInHistory(headCommit, nil)

	if len(result.checkpointIDs) != 2 {
		t.Fatalf("findCheckpointInHistory() returned %d checkpoint IDs, want 2", len(result.checkpointIDs))
	}
	if result.checkpointIDs[0].String() != "0aa0814d9839" {
		t.Errorf("checkpointIDs[0] = %q, want %q", result.checkpointIDs[0].String(), "0aa0814d9839")
	}
	if result.checkpointIDs[1].String() != "33fb587b6fbb" {
		t.Errorf("checkpointIDs[1] = %q, want %q", result.checkpointIDs[1].String(), "33fb587b6fbb")
	}
	if result.newerCommitsExist {
		t.Error("newerCommitsExist should be false when HEAD has the checkpoints")
	}
}

func TestFindBranchCheckpoint_SquashMergeMultipleCheckpoints(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, w, _ := setupResumeTestRepo(t, tmpDir, false)

	// Create two checkpoints on metadata branch with different session IDs
	sessionID1 := "2025-01-01-session-one"
	cpID1 := createCheckpointOnMetadataBranch(t, repo, sessionID1)

	sessionID2 := "2025-01-01-session-two"
	cpID2 := createCheckpointOnMetadataBranchFull(t, repo, sessionID2, id.MustCheckpointID("def456abc123"), time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))

	// Create a squash merge commit with both checkpoint trailers
	testFile := filepath.Join(tmpDir, "squash.txt")
	if err := os.WriteFile(testFile, []byte("squash content"), 0o644); err != nil {
		t.Fatalf("Failed to write file: %v", err)
	}
	if _, err := w.Add("squash.txt"); err != nil {
		t.Fatalf("Failed to add file: %v", err)
	}

	squashMsg := fmt.Sprintf("Squash merge (#1)\n* first feature\n\nEntire-Checkpoint: %s\n\n* second feature\n\nEntire-Checkpoint: %s\n",
		cpID1.String(), cpID2.String())
	_, err := w.Commit(squashMsg, &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Test User",
			Email: "test@example.com",
		},
	})
	if err != nil {
		t.Fatalf("Failed to create squash commit: %v", err)
	}

	// Verify findBranchCheckpoints returns both checkpoint IDs
	result, err := findBranchCheckpoints(repo, "master")
	if err != nil {
		t.Fatalf("findBranchCheckpoints() error = %v", err)
	}
	if len(result.checkpointIDs) != 2 {
		t.Fatalf("findBranchCheckpoints() returned %d checkpoint IDs, want 2", len(result.checkpointIDs))
	}
	if result.checkpointIDs[0].String() != cpID1.String() {
		t.Errorf("checkpointIDs[0] = %q, want %q", result.checkpointIDs[0].String(), cpID1.String())
	}
	if result.checkpointIDs[1].String() != cpID2.String() {
		t.Errorf("checkpointIDs[1] = %q, want %q", result.checkpointIDs[1].String(), cpID2.String())
	}
}

func TestResumeFromCurrentBranch_MultipleCheckpointsSaysLatest(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)
	t.Setenv("ENTIRE_TEST_CLAUDE_PROJECT_DIR", filepath.Join(tmpDir, "claude-projects"))

	repo, w, _ := setupResumeTestRepo(t, tmpDir, false)
	oldID := id.MustCheckpointID("aaa111bbb222")
	newID := id.MustCheckpointID("ccc333ddd444")
	writeCommittedResumeCheckpoint(t, repo, oldID, "session-old", time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))
	writeCommittedResumeCheckpoint(t, repo, newID, "session-new", time.Date(2025, 1, 1, 11, 0, 0, 0, time.UTC))

	if err := os.WriteFile(filepath.Join(tmpDir, "squash.txt"), []byte("squash content"), 0o644); err != nil {
		t.Fatalf("write squash file: %v", err)
	}
	if _, err := w.Add("squash.txt"); err != nil {
		t.Fatalf("add squash file: %v", err)
	}
	commitMsg := fmt.Sprintf("Squash merge\n\nEntire-Checkpoint: %s\n\nEntire-Checkpoint: %s\n", oldID, newID)
	if _, err := w.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{Name: "Test User", Email: "test@example.com"},
	}); err != nil {
		t.Fatalf("commit squash merge: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if err := resumeFromCurrentBranch(context.Background(), &stdout, &stderr, "master", true); err != nil {
		t.Fatalf("resumeFromCurrentBranch() error = %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}

	want := "resuming from the latest checkpoint"
	if !strings.Contains(stdout.String(), want) {
		t.Fatalf("stdout = %q, want substring %q", stdout.String(), want)
	}
}

func TestRestoreSingleSession_RejectsUnsafeCheckpointSessionIDBeforeAgentCalls(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)
	cleanupResumeTestRepo(t, repo, tmpDir)
	ctx := context.Background()
	cpID := id.MustCheckpointID("dddddddddddd")
	writeCommittedResumeCheckpoint(t, repo, cpID, "benign-session", time.Now())
	tamperResumeCheckpointSessionID(t, repo, cpID, 0, ".. ")
	store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	info, err := readCheckpointInfoFromStore(ctx, store, cpID)
	if err != nil {
		t.Fatalf("read checkpoint metadata: %v", err)
	}

	outsidePath := filepath.Join(tmpDir, "transcript.jsonl")
	ag := &recordingResumeAgent{
		sessionDir:  filepath.Join(tmpDir, "sessions"),
		outsidePath: outsidePath,
	}

	var stdout bytes.Buffer
	_, _, err = restoreSingleSession(ctx, &stdout, ag, info.SessionID, cpID, tmpDir, true)
	if err == nil {
		t.Fatalf("restoreSingleSession() with unsafe session ID = nil error, want rejection\nstdout: %s", stdout.String())
	}
	if !strings.Contains(err.Error(), "surrounding whitespace") {
		t.Fatalf("restoreSingleSession() error = %v, want session ID validation error", err)
	}
	if len(ag.resolvedSessionIDs) != 0 || len(ag.writtenSessionIDs) != 0 {
		t.Fatalf("unsafe ID reached agent: resolved=%v written=%v", ag.resolvedSessionIDs, ag.writtenSessionIDs)
	}
	if _, err := os.Stat(outsidePath); !os.IsNotExist(err) {
		t.Fatalf("outside file was created; stat error = %v", err)
	}
}

func TestRestoreLogsOnly_SkipsUnsafeCheckpointSessionIDBeforeAgentCalls(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)
	cleanupResumeTestRepo(t, repo, tmpDir)
	outsidePath := filepath.Join(tmpDir, "transcript.jsonl")
	ag := &recordingResumeAgent{
		sessionDir:  filepath.Join(tmpDir, "sessions"),
		outsidePath: outsidePath,
	}
	t.Cleanup(agent.SnapshotRegistryForTesting())
	agent.Register(ag.Name(), func() agent.Agent { return ag })

	cpID := id.MustCheckpointID("eeeeeeeeeeee")
	createdAt := time.Now()
	writeCommittedResumeCheckpointWithAgent(t, repo, cpID, "safe-session", createdAt, ag.Type())
	writeCommittedResumeCheckpointWithAgent(t, repo, cpID, "benign-session", createdAt.Add(time.Second), ag.Type())
	tamperResumeCheckpointSessionID(t, repo, cpID, 1, ".. ")

	var stdout, stderr bytes.Buffer
	restored, err := strategy.NewManualCommitStrategy().RestoreLogsOnly(t.Context(), &stdout, &stderr, strategy.PendingCheckpoint{
		IsLogsOnly:   true,
		CheckpointID: cpID,
	}, false)
	if err != nil {
		t.Fatalf("RestoreLogsOnly() error = %v", err)
	}
	if len(restored) != 1 || restored[0].SessionID != "safe-session" {
		t.Fatalf("restored sessions = %#v, want only safe-session", restored)
	}
	if len(ag.resolvedSessionIDs) != 2 || ag.resolvedSessionIDs[0] != "safe-session" || ag.resolvedSessionIDs[1] != "safe-session" ||
		len(ag.writtenSessionIDs) != 1 || ag.writtenSessionIDs[0] != "safe-session" {
		t.Fatalf("agent calls: resolved=%v written=%v, want only safe-session", ag.resolvedSessionIDs, ag.writtenSessionIDs)
	}
	if !strings.Contains(stderr.String(), "unsafe session ID") {
		t.Fatalf("stderr = %q, want unsafe session ID warning", stderr.String())
	}
	if _, err := os.Stat(outsidePath); !os.IsNotExist(err) {
		t.Fatalf("outside file was created; stat error = %v", err)
	}
}

func TestRestoreResumeSessions_RejectsUnsafeModernSessionsWithoutLegacyFallback(t *testing.T) {
	tests := []struct {
		name              string
		unsafeIDs         []string
		topLevelSessionID string
		checkpoint        id.CheckpointID
	}{
		{name: "single session", unsafeIDs: []string{".. "}, checkpoint: id.MustCheckpointID("fefefefefefe")},
		{name: "multiple sessions", unsafeIDs: []string{".. ", " .."}, checkpoint: id.MustCheckpointID("ffffffffffff")},
		{
			name:              "multiple sessions with safe top-level ID",
			unsafeIDs:         []string{".. ", " .."},
			topLevelSessionID: "safe-session",
			checkpoint:        id.MustCheckpointID("edededededed"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Chdir(tmpDir)

			repo, _, _ := setupResumeTestRepo(t, tmpDir, false)
			cleanupResumeTestRepo(t, repo, tmpDir)
			outsidePath := filepath.Join(tmpDir, "transcript.jsonl")
			ag := &recordingResumeAgent{
				sessionDir:  filepath.Join(tmpDir, "sessions"),
				outsidePath: outsidePath,
			}
			t.Cleanup(agent.SnapshotRegistryForTesting())
			factoryCalls := 0
			agent.Register(ag.Name(), func() agent.Agent {
				factoryCalls++
				return ag
			})

			createdAt := time.Now()
			for i, unsafeID := range tt.unsafeIDs {
				writeCommittedResumeCheckpointWithAgent(t, repo, tt.checkpoint, fmt.Sprintf("safe-session-%d", i), createdAt.Add(time.Duration(i)*time.Second), ag.Type())
				tamperResumeCheckpointSessionID(t, repo, tt.checkpoint, i, unsafeID)
			}

			store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
			info, err := readCheckpointInfoFromStore(t.Context(), store, tt.checkpoint)
			if err != nil {
				t.Fatalf("read checkpoint metadata: %v", err)
			}
			if info.SessionCount != len(tt.unsafeIDs) || len(info.SessionIDs) != len(tt.unsafeIDs) {
				t.Fatalf("checkpoint metadata sessions: count=%d IDs=%v, want %d", info.SessionCount, info.SessionIDs, len(tt.unsafeIDs))
			}
			if tt.topLevelSessionID != "" {
				info.SessionID = tt.topLevelSessionID
			}
			factoryCalls = 0
			ag.getSessionDirCalls = 0

			var stdout, stderr bytes.Buffer
			restored, err := restoreResumeSessions(t.Context(), &stdout, &stderr, info, false)
			if err == nil {
				t.Fatal("restoreResumeSessions() error = nil, want unsafe session ID rejection")
			}
			if !strings.Contains(err.Error(), "unsafe checkpoint session ID") {
				t.Fatalf("restoreResumeSessions() error = %v, want unsafe checkpoint session ID rejection", err)
			}
			if len(restored) != 0 {
				t.Fatalf("restored sessions = %#v, want none", restored)
			}
			if factoryCalls != 0 || ag.getSessionDirCalls != 0 {
				t.Fatalf("unsafe IDs triggered agent setup: factories=%d session-dir calls=%d", factoryCalls, ag.getSessionDirCalls)
			}
			if len(ag.resolvedSessionIDs) != 0 || len(ag.writtenSessionIDs) != 0 {
				t.Fatalf("unsafe IDs reached agent: resolved=%v written=%v", ag.resolvedSessionIDs, ag.writtenSessionIDs)
			}
			if got := strings.Count(stderr.String(), "unsafe session ID"); got != len(tt.unsafeIDs) {
				t.Fatalf("unsafe session warnings = %d, want %d\nstderr: %s", got, len(tt.unsafeIDs), stderr.String())
			}
			if _, err := os.Stat(outsidePath); !os.IsNotExist(err) {
				t.Fatalf("outside file was created; stat error = %v", err)
			}
			if _, err := os.Stat(ag.sessionDir); !os.IsNotExist(err) {
				t.Fatalf("unsafe IDs created the agent session directory; stat error = %v", err)
			}
		})
	}
}

func TestRestoreResumeSessions_PreservesSafeSingleSessionNoTranscriptFallback(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)
	cleanupResumeTestRepo(t, repo, tmpDir)
	ag := &recordingResumeAgent{sessionDir: filepath.Join(tmpDir, "sessions")}
	t.Cleanup(agent.SnapshotRegistryForTesting())
	agent.Register(ag.Name(), func() agent.Agent { return ag })

	cpID := id.MustCheckpointID("fafafafafafa")
	const sessionID = "safe-session"
	writeCommittedResumeCheckpointWithTranscript(t, repo, cpID, sessionID, time.Now(), ag.Type(), nil)
	store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	info, err := readCheckpointInfoFromStore(t.Context(), store, cpID)
	if err != nil {
		t.Fatalf("read checkpoint metadata: %v", err)
	}

	var stdout, stderr bytes.Buffer
	restored, err := restoreResumeSessions(t.Context(), &stdout, &stderr, info, false)
	if err != nil {
		t.Fatalf("restoreResumeSessions() error = %v", err)
	}
	if len(restored) != 0 {
		t.Fatalf("restored sessions = %#v, want none", restored)
	}
	if !strings.Contains(stdout.String(), "session log not available") {
		t.Fatalf("stdout = %q, want missing-log message", stdout.String())
	}
	if want := ag.FormatResumeCommand(sessionID); !strings.Contains(stdout.String(), want) {
		t.Fatalf("stdout = %q, want resume command %q", stdout.String(), want)
	}
}

func TestRestoreResumeSessions_PreservesLegacySingleSessionFallback(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)
	cleanupResumeTestRepo(t, repo, tmpDir)
	ag := &recordingResumeAgent{sessionDir: filepath.Join(tmpDir, "sessions")}
	t.Cleanup(agent.SnapshotRegistryForTesting())
	agent.Register(ag.Name(), func() agent.Agent { return ag })

	cpID := id.MustCheckpointID("abababababab")
	const sessionID = "legacy-session"
	writeCommittedResumeCheckpointWithAgent(t, repo, cpID, sessionID, time.Now(), "")
	metadata := &strategy.CheckpointInfo{
		CheckpointID: cpID,
		SessionID:    sessionID,
		Agent:        ag.Type(),
	}

	var stdout, stderr bytes.Buffer
	restored, err := restoreResumeSessions(t.Context(), &stdout, &stderr, metadata, true)
	if err != nil {
		t.Fatalf("restoreResumeSessions() error = %v", err)
	}
	if len(restored) != 1 || restored[0].SessionID != sessionID {
		t.Fatalf("restored sessions = %#v, want legacy session", restored)
	}
	if len(ag.writtenSessionIDs) != 1 || ag.writtenSessionIDs[0] != sessionID {
		t.Fatalf("written sessions = %v, want %q", ag.writtenSessionIDs, sessionID)
	}
}

func TestRestoreSingleSession_UsesV1TranscriptAndReturnsRestoredSession(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)

	if err := os.MkdirAll(filepath.Join(tmpDir, ".entire"), 0o755); err != nil {
		t.Fatalf("failed to create settings dir: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(tmpDir, ".entire", "settings.json"),
		[]byte(`{"enabled": true}`),
		0o644,
	); err != nil {
		t.Fatalf("failed to write settings: %v", err)
	}

	ctx := context.Background()
	cpID := id.MustCheckpointID("abc123abc123")
	sessionID := "resume-v1-fallback-session"
	raw := []byte(`{"type":"user","message":{"content":[{"type":"text","text":"resume v1 fallback"}]}}` + "\n")

	v1Store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	if err := v1Store.Write(ctx, checkpoint.Session{
		CheckpointID: cpID,
		SessionID:    sessionID,
		Strategy:     "manual-commit",
		Transcript:   redact.AlreadyRedacted(raw),
		AuthorName:   "Test",
		AuthorEmail:  "test@example.com",
	}); err != nil {
		t.Fatalf("failed to write v1 checkpoint: %v", err)
	}

	ag := &recordingResumeAgent{sessionDir: filepath.Join(tmpDir, "sessions")}
	var stdout bytes.Buffer
	restored, ok, err := restoreSingleSession(ctx, &stdout, ag, sessionID, cpID, tmpDir, true)
	if err != nil {
		t.Fatalf("restoreSingleSession() error = %v", err)
	}
	if !ok {
		t.Fatal("restoreSingleSession() ok = false, want true")
	}
	if restored.SessionID != sessionID {
		t.Fatalf("restored SessionID = %q, want %q", restored.SessionID, sessionID)
	}
	if restored.Agent != ag.Type() {
		t.Fatalf("restored Agent = %q, want %q", restored.Agent, ag.Type())
	}
	if restored.CheckpointID != cpID.String() {
		t.Fatalf("restored CheckpointID = %q, want %q", restored.CheckpointID, cpID.String())
	}

	if ag.writtenSession == nil {
		t.Fatal("restoreSingleSession() did not restore a session")
	}
	if string(ag.writtenSession.NativeData) != string(raw) {
		t.Fatalf("restored transcript = %q, want %q", string(ag.writtenSession.NativeData), string(raw))
	}
	if strings.Contains(stdout.String(), "session log not available") {
		t.Fatalf("restoreSingleSession() reported missing log: %q", stdout.String())
	}
}

func TestRestoreSingleSession_NoTranscriptDoesNotReportRestored(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	setupResumeTestRepo(t, tmpDir, false)

	ctx := context.Background()
	cpID := id.MustCheckpointID("abc123abc123")
	sessionID := "resume-missing-transcript-session"

	ag := &recordingResumeAgent{sessionDir: filepath.Join(tmpDir, "sessions")}
	var stdout bytes.Buffer
	_, ok, err := restoreSingleSession(ctx, &stdout, ag, sessionID, cpID, tmpDir, false)
	if err != nil {
		t.Fatalf("restoreSingleSession() error = %v", err)
	}
	if ok {
		t.Fatal("restoreSingleSession() ok = true, want false")
	}
	if ag.writtenSession != nil {
		t.Fatalf("restoreSingleSession() wrote a session despite missing transcript: %#v", ag.writtenSession)
	}
	if !strings.Contains(stdout.String(), "session log not available") {
		t.Fatalf("restoreSingleSession() output = %q, want missing log message", stdout.String())
	}
	if !strings.Contains(stdout.String(), "\nTo continue this session:\n") {
		t.Fatalf("restoreSingleSession() output = %q, want continuation header", stdout.String())
	}
	wantCommand := "  " + ag.FormatResumeCommand(sessionID) + "\n"
	if !strings.Contains(stdout.String(), wantCommand) {
		t.Fatalf("restoreSingleSession() output = %q, want command %q", stdout.String(), wantCommand)
	}
}

func TestCheckRemoteMetadata_MetadataExistsOnRemote(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)

	// Create checkpoint metadata on local entire/checkpoints/v1 branch
	sessionID := "2025-01-01-test-session"
	checkpointID := id.MustCheckpointID("abc123def456")
	writeCommittedResumeCheckpointWithAgent(
		t,
		repo,
		checkpointID,
		sessionID,
		time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		"",
	)

	// Copy the local entire/checkpoints/v1 to origin/entire/checkpoints/v1 (simulate remote)
	localRef, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	if err != nil {
		t.Fatalf("Failed to get local metadata branch: %v", err)
	}
	remoteRef := plumbing.NewHashReference(
		plumbing.NewRemoteReferenceName("origin", paths.MetadataBranchName),
		localRef.Hash(),
	)
	if err := repo.Storer.SetReference(remoteRef); err != nil {
		t.Fatalf("Failed to create remote ref: %v", err)
	}

	// Delete local entire/checkpoints/v1 branch to simulate "not fetched yet"
	if err := repo.Storer.RemoveReference(plumbing.NewBranchReferenceName(paths.MetadataBranchName)); err != nil {
		t.Fatalf("Failed to remove local metadata branch: %v", err)
	}

	// Call checkRemoteMetadata - should find metadata on the remote tree and
	// attempt to resume, but fail because the test checkpoint has no agent field.
	_, err = checkRemoteMetadata(context.Background(), os.Stdout, os.Stderr, checkpointID, checkpoint.DefaultV1Refs())
	if err == nil {
		t.Error("checkRemoteMetadata() should return error when agent is missing from metadata")
	} else if !strings.Contains(err.Error(), "failed to resolve agent") {
		t.Errorf("checkRemoteMetadata() expected agent resolution error, got: %v", err)
	}
}

func TestCheckRemoteMetadata_NoRemoteMetadataBranch(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)

	// Delete local entire/checkpoints/v1 branch
	if err := repo.Storer.RemoveReference(plumbing.NewBranchReferenceName(paths.MetadataBranchName)); err != nil {
		t.Fatalf("Failed to remove local metadata branch: %v", err)
	}

	// Don't create any remote ref - simulating no remote entire/checkpoints/v1

	// Call checkRemoteMetadata - should handle gracefully (no remote branch)
	_, err := checkRemoteMetadata(
		context.Background(),
		os.Stdout,
		os.Stderr,
		id.MustCheckpointID("aaa111bbb222"),
		checkpoint.DefaultV1Refs(),
	)
	if err != nil {
		t.Errorf("checkRemoteMetadata() returned error when no remote branch: %v", err)
	}
}

func TestCheckRemoteMetadata_CheckpointNotOnRemote(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)

	// Create checkpoint metadata on local entire/checkpoints/v1 branch
	sessionID := "2025-01-01-test-session"
	writeCommittedResumeCheckpoint(
		t,
		repo,
		id.MustCheckpointID("abc123def456"),
		sessionID,
		time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
	)

	// Copy the local entire/checkpoints/v1 to origin/entire/checkpoints/v1 (simulate remote)
	localRef, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	if err != nil {
		t.Fatalf("Failed to get local metadata branch: %v", err)
	}
	remoteRef := plumbing.NewHashReference(
		plumbing.NewRemoteReferenceName("origin", paths.MetadataBranchName),
		localRef.Hash(),
	)
	if err := repo.Storer.SetReference(remoteRef); err != nil {
		t.Fatalf("Failed to create remote ref: %v", err)
	}

	// Delete local entire/checkpoints/v1 branch
	if err := repo.Storer.RemoveReference(plumbing.NewBranchReferenceName(paths.MetadataBranchName)); err != nil {
		t.Fatalf("Failed to remove local metadata branch: %v", err)
	}

	// Call checkRemoteMetadata with a DIFFERENT checkpoint ID (not on remote)
	_, err = checkRemoteMetadata(
		context.Background(),
		os.Stdout,
		os.Stderr,
		id.MustCheckpointID("abcd12345678"),
		checkpoint.DefaultV1Refs(),
	)
	if err != nil {
		t.Errorf("checkRemoteMetadata() returned error for missing checkpoint: %v", err)
	}
}

// makeLocalMetadataBranchStale advances origin/entire/checkpoints/v1 to the
// current local hash and rewinds the local ref back to baseHash, leaving the
// local metadata branch behind its remote-tracking counterpart. Returns the
// hash the remote-tracking ref now points at.
func makeLocalMetadataBranchStale(t *testing.T, repo *git.Repository, baseHash plumbing.Hash) plumbing.Hash {
	t.Helper()
	localRefName := plumbing.NewBranchReferenceName(paths.MetadataBranchName)
	current, err := repo.Reference(localRefName, true)
	if err != nil {
		t.Fatalf("read advanced metadata branch ref: %v", err)
	}
	if current.Hash() == baseHash {
		t.Fatalf("makeLocalMetadataBranchStale: local ref must have advanced past baseHash before calling")
	}
	remoteRefName := plumbing.NewRemoteReferenceName("origin", paths.MetadataBranchName)
	if err := repo.Storer.SetReference(plumbing.NewHashReference(remoteRefName, current.Hash())); err != nil {
		t.Fatalf("set remote-tracking ref: %v", err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(localRefName, baseHash)); err != nil {
		t.Fatalf("rewind local metadata branch: %v", err)
	}
	return current.Hash()
}

// readMetadataBranchHash returns the current hash of refs/heads/entire/checkpoints/v1.
func readMetadataBranchHash(t *testing.T, repo *git.Repository) plumbing.Hash {
	t.Helper()
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	if err != nil {
		t.Fatalf("read metadata branch ref: %v", err)
	}
	return ref.Hash()
}

// Before the fix, promoteRemoteTrackingMetadataBranch returned early whenever
// the local ref existed, even when it was behind the remote-tracking ref —
// so downstream metadata readers using the local ref missed checkpoints
// already fetched into refs/remotes/origin/...
func TestPromoteRemoteTrackingMetadataBranch_FastForwardsStaleLocal(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)
	// Configure origin so the election elects it — promotion is confined to
	// the elected remote's tracking ref.
	testutil.AddRemote(t, tmpDir, "origin", "https://example.com/origin.git")

	initialHash := readMetadataBranchHash(t, repo)
	_ = createCheckpointOnMetadataBranch(t, repo, "2025-01-01-test-session-uuid")
	descendantHash := makeLocalMetadataBranchStale(t, repo, initialHash)

	promoteRemoteTrackingPrimary(context.Background(), repo, checkpoint.DefaultV1Refs())

	if got := readMetadataBranchHash(t, repo); got != descendantHash {
		t.Errorf("local should be fast-forwarded to remote-tracking ref: got %s, want %s", got, descendantHash)
	}
}

// End-to-end coverage for the same bug: when a fresh checkpoint has been
// pushed to origin but the user's local entire/checkpoints/v1 ref is behind,
// `entire resume` previously printed "session log not available" because the
// committed-checkpoint reader only falls back to origin/... when the local
// ref is missing entirely.
func TestResumeFromCurrentBranch_FastForwardsStaleLocalMetadata(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	t.Setenv("ENTIRE_TEST_CLAUDE_PROJECT_DIR", filepath.Join(tmpDir, "claude-projects"))

	repo, w, _ := setupResumeTestRepo(t, tmpDir, false)
	// Configure origin so the election elects it — the stale-local promotion
	// this test pins is confined to the elected remote's tracking ref.
	testutil.AddRemote(t, tmpDir, "origin", "https://example.com/origin.git")
	initialHash := readMetadataBranchHash(t, repo)

	ctx := context.Background()
	cpID := id.MustCheckpointID("abc123def456")
	rawTranscript := []byte(`{"type":"user","message":{"content":[{"type":"text","text":"hi"}]}}` + "\n")

	// Agent must be set so RestoreLogsOnly can resolve a session-write target.
	v1Store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	if err := v1Store.Write(ctx, checkpoint.Session{
		CheckpointID: cpID,
		SessionID:    "2025-01-01-test-session-uuid",
		Strategy:     "manual-commit",
		Transcript:   redact.AlreadyRedacted(rawTranscript),
		Agent:        agent.AgentTypeClaudeCode,
		AuthorName:   "Test",
		AuthorEmail:  "test@example.com",
	}); err != nil {
		t.Fatalf("WriteCommitted: %v", err)
	}

	descendantHash := makeLocalMetadataBranchStale(t, repo, initialHash)

	featureFile := filepath.Join(tmpDir, "feature.txt")
	if err := os.WriteFile(featureFile, []byte("feature content"), 0o644); err != nil {
		t.Fatalf("write feature file: %v", err)
	}
	if _, err := w.Add("feature.txt"); err != nil {
		t.Fatalf("add feature file: %v", err)
	}
	if _, err := w.Commit("Add feature\n\nEntire-Checkpoint: "+cpID.String(), &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@example.com"},
	}); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if err := resumeFromCurrentBranch(ctx, &stdout, &stderr, "master", true); err != nil {
		t.Fatalf("resumeFromCurrentBranch error: %v\nstdout: %s\nstderr: %s",
			err, stdout.String(), stderr.String())
	}

	combined := stdout.String() + stderr.String()
	if strings.Contains(combined, "session log not available") {
		t.Errorf("resume reported missing log even though origin has the checkpoint metadata:\n%s", combined)
	}
	// Positive pin: the stale local ref must actually have been fast-forwarded
	// to the elected remote's tracking ref — without this the test passes
	// vacuously when the promotion silently no-ops.
	if got := readMetadataBranchHash(t, repo); got != descendantHash {
		t.Errorf("resume should fast-forward the stale local metadata branch: got %s, want %s", got, descendantHash)
	}
}

func TestResumeFromCurrentBranch_NoMetadataAvailable(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	// Set up a fake Claude project directory for testing
	claudeDir := filepath.Join(tmpDir, "claude-projects")
	t.Setenv("ENTIRE_TEST_CLAUDE_PROJECT_DIR", claudeDir)

	repo, w, _ := setupResumeTestRepo(t, tmpDir, false)

	// Create checkpoint metadata on local entire/checkpoints/v1 branch
	sessionID := "2025-01-01-test-session-uuid"
	checkpointID := createCheckpointOnMetadataBranch(t, repo, sessionID)

	// Delete local entire/checkpoints/v1 branch to simulate "not fetched yet".
	// Don't create a remote ref — getMetadataTree falls back to
	// GetRemoteMetadataBranchTree which reads refs/remotes/origin/... directly,
	// so a remote ref would let it succeed without a real fetch.
	if err := repo.Storer.RemoveReference(plumbing.NewBranchReferenceName(paths.MetadataBranchName)); err != nil {
		t.Fatalf("Failed to remove local metadata branch: %v", err)
	}

	// Create a commit with the checkpoint trailer
	testFile := filepath.Join(tmpDir, "feature.txt")
	if err := os.WriteFile(testFile, []byte("feature content"), 0o644); err != nil {
		t.Fatalf("Failed to write feature file: %v", err)
	}
	if _, err := w.Add("feature.txt"); err != nil {
		t.Fatalf("Failed to add feature file: %v", err)
	}

	commitMsg := "Add feature\n\nEntire-Checkpoint: " + checkpointID.String()
	var err error
	_, err = w.Commit(commitMsg, &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Test User",
			Email: "test@example.com",
		},
	})
	if err != nil {
		t.Fatalf("Failed to create commit with checkpoint: %v", err)
	}

	// Run resumeFromCurrentBranch - no local or remote metadata branch exists,
	// so checkRemoteMetadata prints an informational message and returns nil.
	err = resumeFromCurrentBranch(context.Background(), io.Discard, io.Discard, "master", false)
	if err != nil {
		t.Errorf("resumeFromCurrentBranch() returned unexpected error: %v", err)
	}
}

func TestDisplayRestoredSessions_SingleSessionOutput(t *testing.T) {
	t.Parallel()

	session := strategy.RestoredSession{
		SessionID: "2026-02-02-resume-output",
		Agent:     "Claude Code",
		Prompt:    "Implement auth",
		CreatedAt: time.Date(2026, time.February, 2, 12, 0, 0, 0, time.UTC),
	}

	ag, err := strategy.ResolveAgentForResume(session.Agent)
	if err != nil {
		t.Fatalf("ResolveAgentForResume() error = %v", err)
	}

	var output bytes.Buffer
	if err := displayRestoredSessions(&output, []strategy.RestoredSession{session}); err != nil {
		t.Fatalf("displayRestoredSessions() error = %v", err)
	}

	got := output.String()
	if !strings.Contains(got, "✓ Restored session 2026-02-02-resume-output.\n") {
		t.Fatalf("displayRestoredSessions() missing session header, got: %q", got)
	}
	if !strings.Contains(got, "\nTo continue this session:\n") {
		t.Fatalf("displayRestoredSessions() missing continuation header, got: %q", got)
	}
	wantCommand := "  " + ag.FormatResumeCommand(session.SessionID) + "  # Implement auth\n"
	if !strings.Contains(got, wantCommand) {
		t.Fatalf("displayRestoredSessions() missing command %q in %q", wantCommand, got)
	}
}

func TestDisplayRestoredSessions_CodexShowsResumeCommand(t *testing.T) {
	t.Parallel()

	session := strategy.RestoredSession{
		SessionID: "019d6d29-8cf7-7fe3-adc9-8c3e4d9d5603",
		Agent:     "Codex",
		Prompt:    "Can you take a look at the go code",
		CreatedAt: time.Date(2026, time.April, 8, 18, 46, 0, 0, time.UTC),
	}

	ag, err := strategy.ResolveAgentForResume(session.Agent)
	if err != nil {
		t.Fatalf("ResolveAgentForResume() error = %v", err)
	}

	var output bytes.Buffer
	if err := displayRestoredSessions(&output, []strategy.RestoredSession{session}); err != nil {
		t.Fatalf("displayRestoredSessions() error = %v", err)
	}

	got := output.String()
	if !strings.Contains(got, "✓ Restored session 019d6d29-8cf7-7fe3-adc9-8c3e4d9d5603.\n") {
		t.Fatalf("displayRestoredSessions() missing session header, got: %q", got)
	}
	if !strings.Contains(got, "\nTo continue this session:\n") {
		t.Fatalf("displayRestoredSessions() missing continuation header, got: %q", got)
	}
	wantCommand := "  " + ag.FormatResumeCommand(session.SessionID) + "  # Can you take a look at the go code\n"
	if !strings.Contains(got, wantCommand) {
		t.Fatalf("displayRestoredSessions() missing command %q in %q", wantCommand, got)
	}
}

// Not parallel: uses t.Chdir()
func TestGetMetadataTree_SucceedsWithLocalBranch(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)

	// Create checkpoint metadata on the local metadata branch
	sessionID := "2025-01-01-metadata-tree-test"
	_ = createCheckpointOnMetadataBranch(t, repo, sessionID)

	// No origin remote, no checkpoint_remote — only local branch
	tree, freshRepo, err := getMetadataTree(context.Background())
	if err != nil {
		t.Fatalf("getMetadataTree() error = %v", err)
	}
	if tree == nil {
		t.Fatal("getMetadataTree() returned nil tree")
	}
	if freshRepo == nil {
		t.Fatal("getMetadataTree() returned nil repo")
	}
}

// The multi-session half of PreservesSafeSingleSessionNoTranscriptFallback. A
// checkpoint whose sessions all carry SAFE IDs but no transcript restores
// nothing, and must still say so: gating the fallback on the session count made
// this exit 0 having printed "Restoring 2 sessions from checkpoint:" and
// nothing else, which is indistinguishable from a successful resume.
func TestRestoreResumeSessions_PreservesSafeMultiSessionNoTranscriptFallback(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)
	cleanupResumeTestRepo(t, repo, tmpDir)
	ag := &recordingResumeAgent{sessionDir: filepath.Join(tmpDir, "sessions")}
	t.Cleanup(agent.SnapshotRegistryForTesting())
	agent.Register(ag.Name(), func() agent.Agent { return ag })

	cpID := id.MustCheckpointID("dadadadadada")
	createdAt := time.Now()
	for i := range 2 {
		writeCommittedResumeCheckpointWithTranscript(t, repo, cpID,
			fmt.Sprintf("safe-session-%d", i), createdAt.Add(time.Duration(i)*time.Second), ag.Type(), nil)
	}

	store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	info, err := readCheckpointInfoFromStore(t.Context(), store, cpID)
	if err != nil {
		t.Fatalf("read checkpoint metadata: %v", err)
	}
	if info.SessionCount < 2 {
		t.Fatalf("checkpoint metadata session count = %d, want a multi-session checkpoint", info.SessionCount)
	}

	var stdout, stderr bytes.Buffer
	restored, err := restoreResumeSessions(t.Context(), &stdout, &stderr, info, false)
	if err != nil {
		t.Fatalf("restoreResumeSessions() error = %v", err)
	}
	if len(restored) != 0 {
		t.Fatalf("restored sessions = %#v, want none", restored)
	}
	if !strings.Contains(stdout.String(), "session log not available") {
		t.Fatalf("stdout = %q, want the missing-log message rather than a silent no-op", stdout.String())
	}
	if want := ag.FormatResumeCommand(info.SessionID); !strings.Contains(stdout.String(), want) {
		t.Fatalf("stdout = %q, want resume command %q", stdout.String(), want)
	}
}

// Codex moves archived rollouts to archived_sessions, beside the session
// directory rather than inside it. Resume restores the checkpoint into the live
// store, where `codex resume` looks, and leaves the archived rollout alone.
func TestRestoreResumeSessions_RestoresArchivedCodexSessionIntoLiveStore(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)
	cleanupResumeTestRepo(t, repo, tmpDir)
	home := relocateAgentHome(t, agent.AgentTypeCodex)
	const sessionID = "019a0000-0000-7000-8000-00000000c0de"
	archived := filepath.Join(home, "archived_sessions", "rollout-2026-09-30T10-00-00-"+sessionID+".jsonl")
	writeTranscriptFile(t, archived)

	cpID := id.MustCheckpointID("c0dec0dec0de")
	transcript := []byte(`{"timestamp":"2026-09-30T10:00:00.000Z","type":"session_meta","payload":{"id":"` + sessionID + `","timestamp":"2026-09-30T10:00:00.000Z"}}` + "\n")
	writeCommittedResumeCheckpointWithTranscript(t, repo, cpID, sessionID, time.Now(), agent.AgentTypeCodex, transcript)
	store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	info, err := readCheckpointInfoFromStore(t.Context(), store, cpID)
	if err != nil {
		t.Fatalf("read checkpoint metadata: %v", err)
	}

	var stdout, stderr bytes.Buffer
	restored, err := restoreResumeSessions(t.Context(), &stdout, &stderr, info, false)
	if err != nil {
		t.Fatalf("restoreResumeSessions() error = %v\nstderr: %s", err, stderr.String())
	}
	if len(restored) != 1 || restored[0].SessionID != sessionID {
		t.Fatalf("restored sessions = %#v, want %q\nstderr: %s", restored, sessionID, stderr.String())
	}
	live := filepath.Join(home, "sessions", "2026", "09", "30", "rollout-2026-09-30T10-00-00-"+sessionID+".jsonl")
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("restored rollout: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	if data, err := os.ReadFile(archived); err != nil || string(data) != `{"type":"user"}`+"\n" {
		t.Fatalf("archived rollout = %q, %v; want it untouched", data, err)
	}
}

// A legacy multi-session checkpoint can carry a session with no ID at all:
// readCheckpointInfoFromStore appends every entry and guards `!= ""` on the next
// line. The tamper scan treated that as unsafe, which accused an untouched
// checkpoint and killed the fallback the scan exists to protect.
func TestRestoreResumeSessions_EmptyStoredSessionIDIsNotTampering(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	repo, _, _ := setupResumeTestRepo(t, tmpDir, false)
	cleanupResumeTestRepo(t, repo, tmpDir)
	ag := &recordingResumeAgent{sessionDir: filepath.Join(tmpDir, "sessions")}
	t.Cleanup(agent.SnapshotRegistryForTesting())
	agent.Register(ag.Name(), func() agent.Agent { return ag })

	cpID := id.MustCheckpointID("cbcbcbcbcbcb")
	createdAt := time.Now()
	for i := range 2 {
		writeCommittedResumeCheckpointWithTranscript(t, repo, cpID,
			fmt.Sprintf("safe-session-%d", i), createdAt.Add(time.Duration(i)*time.Second), ag.Type(), nil)
	}

	store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	info, err := readCheckpointInfoFromStore(t.Context(), store, cpID)
	if err != nil {
		t.Fatalf("read checkpoint metadata: %v", err)
	}
	// One session recorded without an ID, as an older checkpoint has it.
	info.SessionIDs = append([]string{""}, info.SessionIDs...)

	var stdout, stderr bytes.Buffer
	restored, err := restoreResumeSessions(t.Context(), &stdout, &stderr, info, false)
	if err != nil {
		t.Fatalf("restoreResumeSessions() error = %v, want the fallback to run", err)
	}
	if len(restored) != 0 {
		t.Fatalf("restored sessions = %#v, want none", restored)
	}
	if !strings.Contains(stdout.String(), "session log not available") {
		t.Fatalf("stdout = %q, want the fallback's missing-log message", stdout.String())
	}
}

// The unavailable-checkpoint message must name where the checkpoint actually
// lives. A git-refs checkpoint is its own ref, so blaming (and suggesting a
// fetch of) the v1 branch is wrong — the branch may well exist.
func TestCheckRemoteMetadata_MessageNamesCheckpointStorage(t *testing.T) {
	const ulid = "01M3PWG7BKWYH0XJKS810J0XEX"
	const ulidRef = "refs/entire/checkpoints/EX/" + ulid
	const hexRef = "refs/entire/checkpoints/22/aaa111bbb222"
	tests := []struct {
		name        string
		refsPrimary bool
		checkpoint  string
		wantPhrase  string
		wantRefs    []string
	}{
		{
			name:       "ulid under branch primary is its own ref",
			checkpoint: ulid,
			wantPhrase: "its metadata is not in the local or remote checkpoint ref " + ulidRef + ".",
			wantRefs:   []string{ulidRef},
		},
		{
			// Read order is the ref, then the pre-migration v1 branch.
			name:        "hex under refs primary is its ref or the v1 branch",
			refsPrimary: true,
			checkpoint:  "aaa111bbb222",
			wantPhrase:  "its metadata is not in the local or remote checkpoint ref " + hexRef + " or " + paths.MetadataBranchName + " branch.",
			wantRefs:    []string{hexRef, paths.MetadataBranchName},
		},
		{
			name:       "hex under branch primary is the v1 branch",
			checkpoint: "aaa111bbb222",
			wantPhrase: "its metadata is not in the local or remote " + paths.MetadataBranchName + " branch.",
			wantRefs:   []string{paths.MetadataBranchName},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.refsPrimary {
				t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", "git-refs")
			}
			tmpDir := t.TempDir()
			t.Chdir(tmpDir)
			setupResumeTestRepo(t, tmpDir, false)
			bare := t.TempDir()
			runGitInDir(t, bare, "init", "--bare")
			runGitInDir(t, tmpDir, "remote", "add", "origin", bare)

			var errW bytes.Buffer
			_, err := checkRemoteMetadata(context.Background(), io.Discard, &errW, id.MustCheckpointID(tt.checkpoint), checkpoint.DefaultV1Refs())
			if err != nil {
				t.Fatalf("checkRemoteMetadata() error = %v", err)
			}
			out := errW.String()
			if !strings.Contains(out, tt.wantPhrase) {
				t.Errorf("message should contain %q; got:\n%s", tt.wantPhrase, out)
			}
			if got := strings.Count(out, "git fetch "); got != len(tt.wantRefs) {
				t.Errorf("message should suggest %d fetch(es), got %d:\n%s", len(tt.wantRefs), got, out)
			}
			for _, ref := range tt.wantRefs {
				wantFetch := "git fetch origin " + ref + ":" + ref
				if !strings.Contains(out, wantFetch) {
					t.Errorf("message should suggest %q; got:\n%s", wantFetch, out)
				}
			}
		})
	}
}
