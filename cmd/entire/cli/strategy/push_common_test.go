package strategy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHasUnpushedBranchRef(t *testing.T) {
	t.Parallel()

	branchName := "entire/checkpoints/v1"

	setupRepo := func(t *testing.T) (*git.Repository, plumbing.Hash) {
		t.Helper()
		tmpDir := t.TempDir()
		testutil.InitRepo(t, tmpDir)
		testutil.WriteFile(t, tmpDir, "f.txt", "init")
		testutil.GitAdd(t, tmpDir, "f.txt")
		testutil.GitCommit(t, tmpDir, "init")

		repo, err := git.PlainOpen(tmpDir)
		require.NoError(t, err)

		head, err := repo.Head()
		require.NoError(t, err)

		localRef := plumbing.NewHashReference(plumbing.NewBranchReferenceName(branchName), head.Hash())
		require.NoError(t, repo.Storer.SetReference(localRef))

		return repo, head.Hash()
	}

	t.Run("no remote tracking ref exists", func(t *testing.T) {
		t.Parallel()
		repo, headHash := setupRepo(t)
		assert.True(t, hasUnpushedBranchRef(repo, "origin", headHash, branchName))
	})

	t.Run("local and remote same hash", func(t *testing.T) {
		t.Parallel()
		repo, headHash := setupRepo(t)

		remoteRef := plumbing.NewHashReference(
			plumbing.NewRemoteReferenceName("origin", branchName),
			headHash,
		)
		require.NoError(t, repo.Storer.SetReference(remoteRef))

		assert.False(t, hasUnpushedBranchRef(repo, "origin", headHash, branchName))
	})

	t.Run("local differs from remote", func(t *testing.T) {
		t.Parallel()
		repo, _ := setupRepo(t)

		differentHash := plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		assert.True(t, hasUnpushedBranchRef(repo, "origin", differentHash, branchName))
	})
}

// setupRepoWithCheckpointBranch creates a temp repo with one commit and a local
// entire/checkpoints/v1 branch pointing at HEAD. Returns the repo directory.
// Caller must call t.Chdir(tmpDir) if needed (not done here to keep the helper composable).
func setupRepoWithCheckpointBranch(t *testing.T) string {
	t.Helper()

	tmpDir := t.TempDir()
	testutil.InitRepo(t, tmpDir)
	testutil.WriteFile(t, tmpDir, "f.txt", "init")
	testutil.GitAdd(t, tmpDir, "f.txt")
	testutil.GitCommit(t, tmpDir, "init")

	repo, err := git.PlainOpen(tmpDir)
	require.NoError(t, err)

	head, err := repo.Head()
	require.NoError(t, err)

	localRef := plumbing.NewHashReference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), head.Hash())
	require.NoError(t, repo.Storer.SetReference(localRef))

	return tmpDir
}

// TestDoPushRef_UnreachableTarget_ReturnsNil exercises the graceful degradation
// path in doPushRef: when the push target is unreachable, the function logs a
// warning and returns nil (no error). This is the core behavior that ensures a
// failing checkpoint remote never blocks the user's main push.
//
// Not parallel: uses t.Chdir() (required for OpenRepository in fetchAndRebaseRefCommon).
func TestDoPushRef_UnreachableTarget_ReturnsNil(t *testing.T) {
	tmpDir := setupRepoWithCheckpointBranch(t)
	t.Chdir(tmpDir)

	ctx := context.Background()

	// Use a non-existent path as the push target. doPushRef will:
	// 1. Try to push (fails — target doesn't exist)
	// 2. Try to fetch+rebase (fails — can't fetch from non-existent path)
	// 3. Log warning and return nil (graceful degradation)
	nonExistentPath := filepath.Join(t.TempDir(), "does-not-exist")
	delivered, moved, err := doPushRef(ctx, nonExistentPath, plumbing.NewBranchReferenceName(paths.MetadataBranchName))
	require.NoError(t, err, "doPushRef should return nil when target is unreachable (graceful degradation)")
	assert.False(t, delivered, "an unreachable target delivered nothing, which err cannot express")
	assert.False(t, moved, "nothing moved on an unreachable target")
}

// TestPushRefIfNeeded_UnreachableTarget_ReturnsNil exercises the full push path
// through pushRefIfNeeded with an unreachable local path target. This verifies
// that the complete production code path (branch existence check -> push attempt ->
// graceful failure) works end-to-end.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestPushRefIfNeeded_UnreachableTarget_ReturnsNil(t *testing.T) {
	tmpDir := setupRepoWithCheckpointBranch(t)
	t.Chdir(tmpDir)

	ctx := context.Background()

	// Push to a non-existent path. pushRefIfNeeded will:
	// 1. Open repository (CWD-based)
	// 2. Verify branch exists locally
	// 3. Since target is not a URL (no :// or @), check hasUnpushedBranchRef
	//    which finds no remote tracking ref -> returns true (has unpushed)
	// 4. Call doPushRef which fails gracefully
	nonExistentPath := filepath.Join(t.TempDir(), "does-not-exist")
	delivered, moved, err := pushRefIfNeeded(ctx, nonExistentPath, plumbing.NewBranchReferenceName(paths.MetadataBranchName), nil)
	require.NoError(t, err, "pushRefIfNeeded should return nil when target is unreachable")
	assert.False(t, delivered, "an unreachable target delivered nothing, which err cannot express")
	assert.False(t, moved, "nothing moved on an unreachable target")
}

// TestPushRefIfNeeded_NonBranchRef verifies that pushRefIfNeeded accepts
// arbitrary refs (not just branches under refs/heads) and pushes them with a
// generic refspec, e.g. refs/entire/checkpoints/custom.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestPushRefIfNeeded_NonBranchRef(t *testing.T) {
	ctx := context.Background()

	tmpDir := setupRepoWithCheckpointBranch(t)

	// Point a non-branch ref at HEAD locally.
	repo, err := git.PlainOpen(tmpDir)
	require.NoError(t, err)
	head, err := repo.Head()
	require.NoError(t, err)
	customRef := plumbing.ReferenceName("refs/entire/checkpoints/synthetic")
	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(customRef, head.Hash())))

	// Create a bare repo as the push target.
	bareDir := t.TempDir()
	testutil.RunGit(t, bareDir, "init", "--bare")

	t.Chdir(tmpDir)

	delivered, _, err := pushRefIfNeeded(ctx, bareDir, customRef, nil)
	require.NoError(t, err, "pushRefIfNeeded should accept a non-branch ref")
	require.True(t, delivered, "the ref reached the bare remote")

	// Verify the ref arrived on the bare remote at the right hash.
	bareRepo, err := git.PlainOpen(bareDir)
	require.NoError(t, err)
	remoteRef, err := bareRepo.Reference(customRef, true)
	require.NoError(t, err, "non-branch ref must exist on the bare remote after push")
	assert.Equal(t, head.Hash(), remoteRef.Hash())
}

// TestPushRefIfNeeded_LocalBareRepo_PushesSuccessfully verifies that
// pushRefIfNeeded works with a local bare repo path as the target.
// This exercises the same code path that PrePush uses when pushTarget()
// returns a URL, but with a local path. It validates the core routing
// behavior: a ref can be pushed to an arbitrary target path.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestPushRefIfNeeded_LocalBareRepo_PushesSuccessfully(t *testing.T) {
	ctx := context.Background()

	tmpDir := setupRepoWithCheckpointBranch(t)

	// Create a bare repo as the push target.
	bareDir := t.TempDir()
	testutil.RunGit(t, bareDir, "init", "--bare")

	t.Chdir(tmpDir)

	// Push using pushRefIfNeeded with the bare repo path as target.
	delivered, moved, err := pushRefIfNeeded(ctx, bareDir, plumbing.NewBranchReferenceName(paths.MetadataBranchName), nil)
	require.NoError(t, err, "pushRefIfNeeded should succeed with a local bare repo target")
	require.True(t, delivered, "a successful push reports delivery")
	assert.True(t, moved, "the ref was new on the bare remote, so the push moved it")

	// Verify the ref arrived on the bare repo.
	verifyCmd := exec.CommandContext(ctx, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+paths.MetadataBranchName)
	verifyCmd.Dir = bareDir
	verifyCmd.Env = testutil.GitIsolatedEnv()
	if output, err := verifyCmd.CombinedOutput(); err != nil {
		t.Errorf("ref should exist on bare remote after push: %v\n%s", err, output)
	}
}

// TestFetchAndRebase_NonBranchRef verifies the fetch+rebase wiring accepts a
// non-branch ref (e.g. refs/entire/checkpoints/custom). Today's resolver doesn't
// emit non-branch refs in PersistentRefs.Push, but the helper must remain
// correct when one is wired in.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestFetchAndRebase_NonBranchRef(t *testing.T) {
	ctx := context.Background()

	tmpDir := setupRepoWithCheckpointBranch(t)

	// Point a non-branch ref at HEAD locally.
	repo, err := git.PlainOpen(tmpDir)
	require.NoError(t, err)
	head, err := repo.Head()
	require.NoError(t, err)
	customRef := plumbing.ReferenceName("refs/entire/checkpoints/synthetic")
	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(customRef, head.Hash())))

	// Bare remote that has the same ref at the same hash so the fetch+rebase
	// resolves to a no-op fast-forward (no rebase work required).
	bareDir := t.TempDir()
	for _, args := range [][]string{
		{"init", "--bare"},
	} {
		testutil.RunGit(t, bareDir, args...)
	}
	bareRepo, err := git.PlainOpen(bareDir)
	require.NoError(t, err)
	require.NoError(t, bareRepo.Storer.SetReference(plumbing.NewHashReference(customRef, head.Hash())))

	t.Chdir(tmpDir)

	require.NoError(t, fetchAndRebaseRefCommon(ctx, "file://"+bareDir, customRef),
		"fetchAndRebaseRefCommon should accept a non-branch ref")

	// The local ref should remain at the same hash.
	got, err := repo.Reference(customRef, true)
	require.NoError(t, err)
	assert.Equal(t, head.Hash(), got.Hash())
}

// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestFetchAndRebase_NonBranchRefDisconnected(t *testing.T) {
	ctx := context.Background()
	testutil.IsolateGitConfigEnv(t)

	customRef := plumbing.ReferenceName("refs/entire/checkpoints/synthetic")
	bareDir := t.TempDir()
	setupDir := t.TempDir()

	gitRun := func(dir string, args ...string) {
		t.Helper()
		testutil.RunGit(t, dir, args...)
	}

	gitRun(bareDir, "init", "--bare", "-b", "main")
	gitRun(setupDir, "clone", bareDir, ".")
	gitRun(setupDir, "config", "user.email", "test@test.com")
	gitRun(setupDir, "config", "user.name", "Test User")
	gitRun(setupDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(setupDir, "README.md"), []byte("# Test"), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "init")
	gitRun(setupDir, "push", "origin", "main")

	gitRun(setupDir, "checkout", "--orphan", "remote-custom")
	gitRun(setupDir, "rm", "-rf", ".")
	remoteDir := filepath.Join(setupDir, "aa", "aaaaaaaaaa")
	require.NoError(t, os.MkdirAll(remoteDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"aaaaaaaaaaaa"}`), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "Checkpoint: aaaaaaaaaaaa")
	gitRun(setupDir, "update-ref", customRef.String(), "HEAD")
	gitRun(setupDir, "push", "origin", customRef.String()+":"+customRef.String())
	gitRun(setupDir, "checkout", "main")

	cloneDir := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0o755))
	gitRun(cloneDir, "clone", bareDir, ".")
	gitRun(cloneDir, "config", "user.email", "test@test.com")
	gitRun(cloneDir, "config", "user.name", "Test User")
	gitRun(cloneDir, "config", "commit.gpgsign", "false")

	gitRun(cloneDir, "checkout", "--orphan", "local-custom")
	gitRun(cloneDir, "rm", "-rf", ".")
	localDir := filepath.Join(cloneDir, "cc", "cccccccccc")
	require.NoError(t, os.MkdirAll(localDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"cccccccccccc"}`), 0o644))
	gitRun(cloneDir, "add", ".")
	gitRun(cloneDir, "commit", "-m", "Checkpoint: cccccccccccc")
	gitRun(cloneDir, "update-ref", customRef.String(), "HEAD")
	gitRun(cloneDir, "checkout", "main")

	t.Chdir(cloneDir)

	err := fetchAndRebaseRefCommon(ctx, "file://"+bareDir, customRef)
	require.NoError(t, err)

	repo, err := git.PlainOpen(cloneDir)
	require.NoError(t, err)

	localRef, err := repo.Reference(customRef, true)
	require.NoError(t, err)
	tipCommit, err := repo.CommitObject(localRef.Hash())
	require.NoError(t, err)
	tree, err := tipCommit.Tree()
	require.NoError(t, err)

	entries := make(map[string]object.TreeEntry)
	require.NoError(t, checkpoint.FlattenTree(repo, tree, "", entries))
	assert.Contains(t, entries, "aa/aaaaaaaaaa/metadata.json", "remote checkpoint should be preserved")
	assert.Contains(t, entries, "cc/cccccccccc/metadata.json", "local checkpoint should be preserved")

	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	assert.ErrorIs(t, err, plumbing.ErrReferenceNotFound, "non-branch reconciliation must not create the primary ref")
}

// TestFetchAndRebase_DivergedBranches verifies that when local and remote
// metadata branches have diverged (shared ancestor, different commits on each),
// fetchAndRebaseRefCommon produces a linear history (no merge commits)
// with all data from both sides preserved.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestFetchAndRebase_DivergedBranches(t *testing.T) {
	ctx := context.Background()
	testutil.IsolateGitConfigEnv(t)
	branchName := paths.MetadataBranchName

	// 1. Create bare origin with a metadata branch containing a base checkpoint
	bareDir := t.TempDir()
	workDir := t.TempDir()
	gitRun := func(dir string, args ...string) {
		testutil.RunGit(t, dir, args...)
	}

	// Init bare + push initial main commit
	gitRun(bareDir, "init", "--bare", "-b", "main")
	gitRun(workDir, "clone", bareDir, ".")
	gitRun(workDir, "config", "user.email", "test@test.com")
	gitRun(workDir, "config", "user.name", "Test User")
	gitRun(workDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "README.md"), []byte("# Test"), 0o644))
	gitRun(workDir, "add", ".")
	gitRun(workDir, "commit", "-m", "init")
	gitRun(workDir, "push", "origin", "main")

	// Create orphan metadata branch with a base checkpoint, push to origin
	gitRun(workDir, "checkout", "--orphan", branchName)
	gitRun(workDir, "rm", "-rf", ".")
	baseDir := filepath.Join(workDir, "aa", "aaaaaaaaaa")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"aaaaaaaaaaaa"}`), 0o644))
	gitRun(workDir, "add", ".")
	gitRun(workDir, "commit", "-m", "Checkpoint: aaaaaaaaaaaa")
	gitRun(workDir, "push", "origin", branchName)
	gitRun(workDir, "checkout", "main")

	// 2. Clone into two separate working directories
	cloneA := filepath.Join(t.TempDir(), "cloneA")
	cloneB := filepath.Join(t.TempDir(), "cloneB")
	require.NoError(t, os.MkdirAll(cloneA, 0o755))
	require.NoError(t, os.MkdirAll(cloneB, 0o755))

	gitRun(cloneA, "clone", bareDir, ".")
	gitRun(cloneA, "config", "user.email", "a@test.com")
	gitRun(cloneA, "config", "user.name", "User A")
	gitRun(cloneA, "config", "commit.gpgsign", "false")

	gitRun(cloneB, "clone", bareDir, ".")
	gitRun(cloneB, "config", "user.email", "b@test.com")
	gitRun(cloneB, "config", "user.name", "User B")
	gitRun(cloneB, "config", "commit.gpgsign", "false")

	// Both clones create local metadata branches tracking origin
	for _, dir := range []string{cloneA, cloneB} {
		gitRun(dir, "branch", branchName, "origin/"+branchName)
	}

	// 3. Add a local-only checkpoint on clone A
	gitRun(cloneA, "checkout", branchName)
	localDir := filepath.Join(cloneA, "bb", "bbbbbbbbbb")
	require.NoError(t, os.MkdirAll(localDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"bbbbbbbbbbbb"}`), 0o644))
	gitRun(cloneA, "add", ".")
	gitRun(cloneA, "commit", "-m", "Checkpoint: bbbbbbbbbbbb")
	gitRun(cloneA, "checkout", "main")

	// 4. Add a remote-only checkpoint via clone B and push it
	gitRun(cloneB, "checkout", branchName)
	remoteDir := filepath.Join(cloneB, "cc", "cccccccccc")
	require.NoError(t, os.MkdirAll(remoteDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"cccccccccccc"}`), 0o644))
	gitRun(cloneB, "add", ".")
	gitRun(cloneB, "commit", "-m", "Checkpoint: cccccccccccc")
	gitRun(cloneB, "push", "origin", branchName)
	gitRun(cloneB, "checkout", "main")

	// 5. Run fetchAndRebaseRefCommon on clone A (diverged: local has bb, remote has cc)
	t.Chdir(cloneA)

	err := fetchAndRebaseRefCommon(ctx, "origin", plumbing.NewBranchReferenceName(branchName))
	require.NoError(t, err)

	// 6. Verify results
	repo, err := git.PlainOpen(cloneA)
	require.NoError(t, err)

	refName := plumbing.NewBranchReferenceName(branchName)
	localRef, err := repo.Reference(refName, true)
	require.NoError(t, err)

	// Walk history and verify it's fully linear (no merge commits)
	current := localRef.Hash()
	for range 10 {
		c, cErr := repo.CommitObject(current)
		require.NoError(t, cErr)
		assert.LessOrEqual(t, len(c.ParentHashes), 1, "expected linear history, commit %s has %d parents", c.Hash, len(c.ParentHashes))
		if len(c.ParentHashes) == 0 {
			break
		}
		current = c.ParentHashes[0]
	}

	// Verify the final tree contains all three checkpoints
	tipCommit, err := repo.CommitObject(localRef.Hash())
	require.NoError(t, err)
	tree, err := tipCommit.Tree()
	require.NoError(t, err)

	entries := make(map[string]object.TreeEntry)
	require.NoError(t, checkpoint.FlattenTree(repo, tree, "", entries))

	assert.Contains(t, entries, "aa/aaaaaaaaaa/metadata.json", "base checkpoint should be preserved")
	assert.Contains(t, entries, "bb/bbbbbbbbbb/metadata.json", "local checkpoint should be preserved")
	assert.Contains(t, entries, "cc/cccccccccc/metadata.json", "remote checkpoint should be preserved")
}

// TestFetchAndRebase_SharedCloneLocalCommitInAlternate verifies that the
// metadata branch replay path can read local-only commits that are present via
// .git/objects/info/alternates. Git CLI can see these objects, but go-git may
// return object not found without the CLI fallback.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestFetchAndRebase_SharedCloneLocalCommitInAlternate(t *testing.T) {
	ctx := context.Background()
	testutil.IsolateGitConfigEnv(t)
	branchName := paths.MetadataBranchName

	bareDir := t.TempDir()
	sourceDir := filepath.Join(t.TempDir(), "source")
	remoteWorkDir := filepath.Join(t.TempDir(), "remote-work")
	cloneDir := filepath.Join(t.TempDir(), "shared-clone")
	gitRun := func(dir string, args ...string) string {
		return testutil.RunGit(t, dir, args...)
	}
	writeCheckpoint := func(dir, shard, rest, checkpointID string) {
		t.Helper()
		cpDir := filepath.Join(dir, shard, rest)
		require.NoError(t, os.MkdirAll(cpDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(cpDir, "metadata.json"),
			[]byte(`{"checkpoint_id":"`+checkpointID+`"}`), 0o644))
	}
	configUser := func(dir, email string) {
		t.Helper()
		gitRun(dir, "config", "user.email", email)
		gitRun(dir, "config", "user.name", "Test User")
		gitRun(dir, "config", "commit.gpgsign", "false")
	}

	gitRun(bareDir, "init", "--bare", "-b", "main")
	gitRun(filepath.Dir(sourceDir), "clone", bareDir, filepath.Base(sourceDir))
	configUser(sourceDir, "source@test.com")
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, "README.md"), []byte("# Test"), 0o644))
	gitRun(sourceDir, "add", ".")
	gitRun(sourceDir, "commit", "-m", "init")
	gitRun(sourceDir, "push", "origin", "main")

	gitRun(sourceDir, "checkout", "--orphan", branchName)
	gitRun(sourceDir, "rm", "-rf", ".")
	writeCheckpoint(sourceDir, "aa", "aaaaaaaaaa", "aaaaaaaaaaaa")
	gitRun(sourceDir, "add", ".")
	gitRun(sourceDir, "commit", "-m", "Checkpoint: aaaaaaaaaaaa")
	gitRun(sourceDir, "push", "origin", branchName)

	writeCheckpoint(sourceDir, "bb", "bbbbbbbbbb", "bbbbbbbbbbbb")
	gitRun(sourceDir, "add", ".")
	gitRun(sourceDir, "commit", "-m", "Checkpoint: bbbbbbbbbbbb")
	localOnlyHash := strings.TrimSpace(gitRun(sourceDir, "rev-parse", "HEAD"))
	gitRun(sourceDir, "checkout", "main")

	gitRun(filepath.Dir(cloneDir), "clone", "--shared", sourceDir, filepath.Base(cloneDir))
	gitRun(cloneDir, "branch", branchName, "origin/"+branchName)
	require.Equal(t, "commit\n", gitRun(cloneDir, "cat-file", "-t", localOnlyHash))
	gitRun(cloneDir, "remote", "set-url", "origin", bareDir)

	gitRun(filepath.Dir(remoteWorkDir), "clone", bareDir, filepath.Base(remoteWorkDir))
	configUser(remoteWorkDir, "remote@test.com")
	gitRun(remoteWorkDir, "checkout", "-b", branchName, "origin/"+branchName)
	writeCheckpoint(remoteWorkDir, "cc", "cccccccccc", "cccccccccccc")
	gitRun(remoteWorkDir, "add", ".")
	gitRun(remoteWorkDir, "commit", "-m", "Checkpoint: cccccccccccc")
	gitRun(remoteWorkDir, "push", "origin", branchName)

	t.Chdir(cloneDir)
	err := fetchAndRebaseRefCommon(ctx, "origin", plumbing.NewBranchReferenceName(branchName))
	require.NoError(t, err)

	treePaths := gitRun(cloneDir, "ls-tree", "-r", "--name-only", branchName)
	assert.Contains(t, treePaths, "aa/aaaaaaaaaa/metadata.json", "base checkpoint should be preserved")
	assert.Contains(t, treePaths, "bb/bbbbbbbbbb/metadata.json", "alternate local checkpoint should be preserved")
	assert.Contains(t, treePaths, "cc/cccccccccc/metadata.json", "remote checkpoint should be preserved")
}

// TestFetchAndRebase_LocalBehind verifies that when local is an ancestor of remote,
// fetchAndRebaseRefCommon fast-forwards.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestFetchAndRebase_LocalBehind(t *testing.T) {
	ctx := context.Background()
	testutil.IsolateGitConfigEnv(t)
	branchName := paths.MetadataBranchName

	bareDir := t.TempDir()
	workDir := t.TempDir()
	gitRun := func(dir string, args ...string) {
		testutil.RunGit(t, dir, args...)
	}

	gitRun(bareDir, "init", "--bare", "-b", "main")
	gitRun(workDir, "clone", bareDir, ".")
	gitRun(workDir, "config", "user.email", "test@test.com")
	gitRun(workDir, "config", "user.name", "Test User")
	gitRun(workDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "README.md"), []byte("# Test"), 0o644))
	gitRun(workDir, "add", ".")
	gitRun(workDir, "commit", "-m", "init")
	gitRun(workDir, "push", "origin", "main")

	// Create metadata branch with base commit
	gitRun(workDir, "checkout", "--orphan", branchName)
	gitRun(workDir, "rm", "-rf", ".")
	baseDir := filepath.Join(workDir, "aa", "aaaaaaaaaa")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"aaaaaaaaaaaa"}`), 0o644))
	gitRun(workDir, "add", ".")
	gitRun(workDir, "commit", "-m", "Checkpoint: aaaaaaaaaaaa")
	gitRun(workDir, "push", "origin", branchName)
	gitRun(workDir, "checkout", "main")

	// Clone
	cloneDir := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0o755))
	gitRun(cloneDir, "clone", bareDir, ".")
	gitRun(cloneDir, "config", "user.email", "test@test.com")
	gitRun(cloneDir, "config", "user.name", "Test User")
	gitRun(cloneDir, "config", "commit.gpgsign", "false")
	gitRun(cloneDir, "branch", branchName, "origin/"+branchName)

	// Add another commit on origin via workDir
	gitRun(workDir, "checkout", branchName)
	remoteDir := filepath.Join(workDir, "bb", "bbbbbbbbbb")
	require.NoError(t, os.MkdirAll(remoteDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"bbbbbbbbbbbb"}`), 0o644))
	gitRun(workDir, "add", ".")
	gitRun(workDir, "commit", "-m", "Checkpoint: bbbbbbbbbbbb")
	gitRun(workDir, "push", "origin", branchName)
	gitRun(workDir, "checkout", "main")

	// Clone is now behind — fetchAndRebase should fast-forward
	t.Chdir(cloneDir)

	err := fetchAndRebaseRefCommon(ctx, "origin", plumbing.NewBranchReferenceName(branchName))
	require.NoError(t, err)

	// Verify local now matches remote
	repo, err := git.PlainOpen(cloneDir)
	require.NoError(t, err)

	localRef, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	require.NoError(t, err)
	remoteRef, err := repo.Reference(plumbing.NewRemoteReferenceName("origin", branchName), true)
	require.NoError(t, err)

	assert.Equal(t, remoteRef.Hash(), localRef.Hash(), "local should fast-forward to remote")
}

// TestFetchAndRebase_MergeBaseOnSecondParent_DoesNotReplayAncestors verifies
// that rebasing a metadata branch with an existing merge commit does not replay
// ancestors older than the true merge-base. Replaying those ancestors can
// resurrect checkpoint shards that the remote deleted after the merge-base.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestFetchAndRebase_MergeBaseOnSecondParent_DoesNotReplayAncestors(t *testing.T) {
	ctx := context.Background()
	testutil.IsolateGitConfigEnv(t)
	branchName := paths.MetadataBranchName

	bareDir := t.TempDir()
	setupDir := t.TempDir()
	gitRun := func(dir string, args ...string) {
		t.Helper()
		testutil.RunGit(t, dir, args...)
	}

	// Initialize origin and seed main.
	gitRun(bareDir, "init", "--bare", "-b", "main")
	gitRun(setupDir, "clone", bareDir, ".")
	gitRun(setupDir, "config", "user.email", "test@test.com")
	gitRun(setupDir, "config", "user.name", "Test User")
	gitRun(setupDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(setupDir, "README.md"), []byte("# Test"), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "init")
	gitRun(setupDir, "push", "origin", "main")

	// Seed metadata branch with checkpoint aa.
	gitRun(setupDir, "checkout", "--orphan", branchName)
	gitRun(setupDir, "rm", "-rf", ".")
	baseDir := filepath.Join(setupDir, "aa", "aaaaaaaaaa")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"aaaaaaaaaaaa"}`), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "Checkpoint: aaaaaaaaaaaa")
	gitRun(setupDir, "push", "origin", branchName)
	gitRun(setupDir, "checkout", "main")

	// Clone twice: local gets the old merge-commit history, remote advances later.
	cloneLocal := filepath.Join(t.TempDir(), "clone-local")
	cloneRemote := filepath.Join(t.TempDir(), "clone-remote")
	require.NoError(t, os.MkdirAll(cloneLocal, 0o755))
	require.NoError(t, os.MkdirAll(cloneRemote, 0o755))

	for _, dir := range []string{cloneLocal, cloneRemote} {
		gitRun(dir, "clone", bareDir, ".")
		gitRun(dir, "config", "user.email", "test@test.com")
		gitRun(dir, "config", "user.name", "Test User")
		gitRun(dir, "config", "commit.gpgsign", "false")
		gitRun(dir, "branch", branchName, "origin/"+branchName)
	}

	// Local commit B: add checkpoint bb.
	gitRun(cloneLocal, "checkout", branchName)
	localDir := filepath.Join(cloneLocal, "bb", "bbbbbbbbbb")
	require.NoError(t, os.MkdirAll(localDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"bbbbbbbbbbbb"}`), 0o644))
	gitRun(cloneLocal, "add", ".")
	gitRun(cloneLocal, "commit", "-m", "Checkpoint: bbbbbbbbbbbb")

	// Remote commit C: add checkpoint cc and push.
	gitRun(cloneRemote, "checkout", branchName)
	remoteDirC := filepath.Join(cloneRemote, "cc", "cccccccccc")
	require.NoError(t, os.MkdirAll(remoteDirC, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteDirC, "metadata.json"),
		[]byte(`{"checkpoint_id":"cccccccccccc"}`), 0o644))
	gitRun(cloneRemote, "add", ".")
	gitRun(cloneRemote, "commit", "-m", "Checkpoint: cccccccccccc")
	gitRun(cloneRemote, "push", "origin", branchName)

	// Local old-style sync: fetch and merge origin/metadata, creating a merge commit.
	gitRun(cloneLocal, "fetch", "origin", branchName)
	gitRun(cloneLocal, "merge", "--no-ff", "--no-edit", "origin/"+branchName)

	// Remote commit D: delete checkpoint aa after C and push.
	require.NoError(t, os.Remove(filepath.Join(cloneRemote, "aa", "aaaaaaaaaa", "metadata.json")))
	gitRun(cloneRemote, "add", "-A")
	remoteDirD := filepath.Join(cloneRemote, "dd", "dddddddddd")
	require.NoError(t, os.MkdirAll(remoteDirD, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteDirD, "metadata.json"),
		[]byte(`{"checkpoint_id":"dddddddddddd"}`), 0o644))
	gitRun(cloneRemote, "add", ".")
	gitRun(cloneRemote, "commit", "-m", "Checkpoint: dddddddddddd")
	gitRun(cloneRemote, "push", "origin", branchName)
	gitRun(cloneRemote, "checkout", "main")
	gitRun(cloneLocal, "checkout", "main")

	// Rebase local metadata branch onto the updated remote tip.
	t.Chdir(cloneLocal)

	err := fetchAndRebaseRefCommon(ctx, "origin", plumbing.NewBranchReferenceName(branchName))
	require.NoError(t, err)

	repo, err := git.PlainOpen(cloneLocal)
	require.NoError(t, err)

	localRef, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	require.NoError(t, err)

	tipCommit, err := repo.CommitObject(localRef.Hash())
	require.NoError(t, err)
	tree, err := tipCommit.Tree()
	require.NoError(t, err)

	entries := make(map[string]object.TreeEntry)
	require.NoError(t, checkpoint.FlattenTree(repo, tree, "", entries))

	current := localRef.Hash()
	for range 10 {
		c, cErr := repo.CommitObject(current)
		require.NoError(t, cErr)
		assert.LessOrEqual(t, len(c.ParentHashes), 1, "replayed history should stay linear, commit %s has %d parents", c.Hash, len(c.ParentHashes))
		if len(c.ParentHashes) == 0 {
			break
		}
		current = c.ParentHashes[0]
	}

	assert.NotContains(t, entries, "aa/aaaaaaaaaa/metadata.json",
		"rebasing should not replay ancestors older than the true merge-base")
	assert.Contains(t, entries, "bb/bbbbbbbbbb/metadata.json", "local checkpoint should be preserved")
	assert.Contains(t, entries, "cc/cccccccccc/metadata.json", "merged remote checkpoint should be preserved")
	assert.Contains(t, entries, "dd/dddddddddd/metadata.json", "new remote checkpoint should be preserved")
}

// TestFetchAndRebase_DoesNotResurrectRemoteOnlyCheckpointFromMerge verifies that
// replaying a local merge commit does not resurrect a checkpoint that only ever
// existed on the remote side of that merge and was later deleted remotely.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestFetchAndRebase_DoesNotResurrectRemoteOnlyCheckpointFromMerge(t *testing.T) {
	ctx := context.Background()
	testutil.IsolateGitConfigEnv(t)
	branchName := paths.MetadataBranchName

	bareDir := t.TempDir()
	setupDir := t.TempDir()
	gitRun := func(dir string, args ...string) {
		t.Helper()
		testutil.RunGit(t, dir, args...)
	}

	gitRun(bareDir, "init", "--bare", "-b", "main")
	gitRun(setupDir, "clone", bareDir, ".")
	gitRun(setupDir, "config", "user.email", "test@test.com")
	gitRun(setupDir, "config", "user.name", "Test User")
	gitRun(setupDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(setupDir, "README.md"), []byte("# Test"), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "init")
	gitRun(setupDir, "push", "origin", "main")

	gitRun(setupDir, "checkout", "--orphan", branchName)
	gitRun(setupDir, "rm", "-rf", ".")
	baseDir := filepath.Join(setupDir, "aa", "aaaaaaaaaa")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"aaaaaaaaaaaa"}`), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "Checkpoint: aaaaaaaaaaaa")
	gitRun(setupDir, "push", "origin", branchName)
	gitRun(setupDir, "checkout", "main")

	cloneLocal := filepath.Join(t.TempDir(), "clone-local")
	cloneRemote := filepath.Join(t.TempDir(), "clone-remote")
	require.NoError(t, os.MkdirAll(cloneLocal, 0o755))
	require.NoError(t, os.MkdirAll(cloneRemote, 0o755))

	for _, dir := range []string{cloneLocal, cloneRemote} {
		gitRun(dir, "clone", bareDir, ".")
		gitRun(dir, "config", "user.email", "test@test.com")
		gitRun(dir, "config", "user.name", "Test User")
		gitRun(dir, "config", "commit.gpgsign", "false")
		gitRun(dir, "branch", branchName, "origin/"+branchName)
	}

	// Local-only checkpoint B.
	gitRun(cloneLocal, "checkout", branchName)
	localDir := filepath.Join(cloneLocal, "bb", "bbbbbbbbbb")
	require.NoError(t, os.MkdirAll(localDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"bbbbbbbbbbbb"}`), 0o644))
	gitRun(cloneLocal, "add", ".")
	gitRun(cloneLocal, "commit", "-m", "Checkpoint: bbbbbbbbbbbb")

	// Remote-only checkpoint E that will later be deleted remotely.
	gitRun(cloneRemote, "checkout", branchName)
	remoteOnlyDir := filepath.Join(cloneRemote, "ee", "eeeeeeeeee")
	require.NoError(t, os.MkdirAll(remoteOnlyDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteOnlyDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"eeeeeeeeeeee"}`), 0o644))
	gitRun(cloneRemote, "add", ".")
	gitRun(cloneRemote, "commit", "-m", "Checkpoint: eeeeeeeeeeee")
	gitRun(cloneRemote, "push", "origin", branchName)

	// Local old-style sync creates merge M that brings in remote-only checkpoint E.
	gitRun(cloneLocal, "fetch", "origin", branchName)
	gitRun(cloneLocal, "merge", "--no-ff", "--no-edit", "origin/"+branchName)

	// Remote deletes E and adds D.
	require.NoError(t, os.Remove(filepath.Join(cloneRemote, "ee", "eeeeeeeeee", "metadata.json")))
	gitRun(cloneRemote, "add", "-A")
	remoteDirD := filepath.Join(cloneRemote, "dd", "dddddddddd")
	require.NoError(t, os.MkdirAll(remoteDirD, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteDirD, "metadata.json"),
		[]byte(`{"checkpoint_id":"dddddddddddd"}`), 0o644))
	gitRun(cloneRemote, "add", ".")
	gitRun(cloneRemote, "commit", "-m", "Checkpoint: dddddddddddd")
	gitRun(cloneRemote, "push", "origin", branchName)
	gitRun(cloneRemote, "checkout", "main")
	gitRun(cloneLocal, "checkout", "main")

	t.Chdir(cloneLocal)

	err := fetchAndRebaseRefCommon(ctx, "origin", plumbing.NewBranchReferenceName(branchName))
	require.NoError(t, err)

	repo, err := git.PlainOpen(cloneLocal)
	require.NoError(t, err)

	localRef, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	require.NoError(t, err)

	tipCommit, err := repo.CommitObject(localRef.Hash())
	require.NoError(t, err)
	tree, err := tipCommit.Tree()
	require.NoError(t, err)

	entries := make(map[string]object.TreeEntry)
	require.NoError(t, checkpoint.FlattenTree(repo, tree, "", entries))

	assert.Contains(t, entries, "bb/bbbbbbbbbb/metadata.json", "local checkpoint should be preserved")
	assert.Contains(t, entries, "dd/dddddddddd/metadata.json", "new remote checkpoint should be preserved")
	assert.NotContains(t, entries, "ee/eeeeeeeeee/metadata.json",
		"replaying the local merge should not resurrect a remote-only checkpoint deleted later on the remote")
}

// TestFetchAndRebase_NonOriginRemote_ReconcilesFetchedRef verifies that
// fetchAndRebaseRefCommon reconciles against the remote that was actually
// fetched instead of assuming origin.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestFetchAndRebase_NonOriginRemote_ReconcilesFetchedRef(t *testing.T) {
	ctx := context.Background()
	testutil.IsolateGitConfigEnv(t)
	branchName := paths.MetadataBranchName

	bareDir := t.TempDir()
	setupDir := t.TempDir()
	gitRun := func(dir string, args ...string) {
		t.Helper()
		testutil.RunGit(t, dir, args...)
	}

	gitRun(bareDir, "init", "--bare", "-b", "main")
	gitRun(setupDir, "clone", bareDir, ".")
	gitRun(setupDir, "config", "user.email", "test@test.com")
	gitRun(setupDir, "config", "user.name", "Test User")
	gitRun(setupDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(setupDir, "README.md"), []byte("# Test"), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "init")
	gitRun(setupDir, "push", "origin", "main")

	gitRun(setupDir, "checkout", "--orphan", branchName)
	gitRun(setupDir, "rm", "-rf", ".")
	baseDir := filepath.Join(setupDir, "aa", "aaaaaaaaaa")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"aaaaaaaaaaaa"}`), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "Checkpoint: aaaaaaaaaaaa")
	gitRun(setupDir, "push", "origin", branchName)
	gitRun(setupDir, "checkout", "main")

	cloneDir := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0o755))
	gitRun(cloneDir, "clone", bareDir, ".")
	gitRun(cloneDir, "config", "user.email", "test@test.com")
	gitRun(cloneDir, "config", "user.name", "Test User")
	gitRun(cloneDir, "config", "commit.gpgsign", "false")
	gitRun(cloneDir, "remote", "rename", "origin", "backup")
	gitRun(cloneDir, "branch", branchName, "backup/"+branchName)

	// Replace local metadata with a disconnected orphan commit.
	gitRun(cloneDir, "checkout", "--orphan", "temp-orphan")
	gitRun(cloneDir, "rm", "-rf", ".")
	localDir := filepath.Join(cloneDir, "cc", "cccccccccc")
	require.NoError(t, os.MkdirAll(localDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"cccccccccccc"}`), 0o644))
	gitRun(cloneDir, "add", ".")
	gitRun(cloneDir, "commit", "-m", "Checkpoint: cccccccccccc")
	gitRun(cloneDir, "branch", "-f", branchName, "temp-orphan")
	gitRun(cloneDir, "checkout", "main")

	// Create stale origin tracking data that must be ignored by reconciliation.
	repo, err := git.PlainOpen(cloneDir)
	require.NoError(t, err)
	localRefBeforeFetch, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	require.NoError(t, err)
	staleOriginRef := plumbing.NewHashReference(
		plumbing.NewRemoteReferenceName("origin", branchName),
		localRefBeforeFetch.Hash(),
	)
	require.NoError(t, repo.Storer.SetReference(staleOriginRef))

	t.Chdir(cloneDir)

	err = fetchAndRebaseRefCommon(ctx, "backup", plumbing.NewBranchReferenceName(branchName))
	require.NoError(t, err)

	repo, err = git.PlainOpen(cloneDir)
	require.NoError(t, err)

	localRef, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	require.NoError(t, err)
	backupRef, err := repo.Reference(plumbing.NewRemoteReferenceName("backup", branchName), true)
	require.NoError(t, err)

	tipCommit, err := repo.CommitObject(localRef.Hash())
	require.NoError(t, err)
	require.Len(t, tipCommit.ParentHashes, 1)
	assert.Equal(t, backupRef.Hash(), tipCommit.ParentHashes[0], "reconciliation should use the fetched remote tip")

	tree, err := tipCommit.Tree()
	require.NoError(t, err)

	entries := make(map[string]object.TreeEntry)
	require.NoError(t, checkpoint.FlattenTree(repo, tree, "", entries))
	assert.Contains(t, entries, "aa/aaaaaaaaaa/metadata.json", "remote checkpoint should be preserved")
	assert.Contains(t, entries, "cc/cccccccccc/metadata.json", "local checkpoint should be preserved")
}

// TestFetchAndRebase_URLTarget_ReconcilesFetchedTempRef verifies that URL
// targets reconcile against the temporary fetched ref instead of any origin
// tracking state.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestFetchAndRebase_URLTarget_ReconcilesFetchedTempRef(t *testing.T) {
	ctx := context.Background()
	testutil.IsolateGitConfigEnv(t)
	branchName := paths.MetadataBranchName

	bareDir := t.TempDir()
	setupDir := t.TempDir()
	gitRun := func(dir string, args ...string) {
		t.Helper()
		testutil.RunGit(t, dir, args...)
	}

	gitRun(bareDir, "init", "--bare", "-b", "main")
	gitRun(setupDir, "clone", bareDir, ".")
	gitRun(setupDir, "config", "user.email", "test@test.com")
	gitRun(setupDir, "config", "user.name", "Test User")
	gitRun(setupDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(setupDir, "README.md"), []byte("# Test"), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "init")
	gitRun(setupDir, "push", "origin", "main")

	gitRun(setupDir, "checkout", "--orphan", branchName)
	gitRun(setupDir, "rm", "-rf", ".")
	baseDir := filepath.Join(setupDir, "aa", "aaaaaaaaaa")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"aaaaaaaaaaaa"}`), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "Checkpoint: aaaaaaaaaaaa")
	gitRun(setupDir, "push", "origin", branchName)
	gitRun(setupDir, "checkout", "main")

	cloneDir := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0o755))
	gitRun(cloneDir, "clone", bareDir, ".")
	gitRun(cloneDir, "config", "user.email", "test@test.com")
	gitRun(cloneDir, "config", "user.name", "Test User")
	gitRun(cloneDir, "config", "commit.gpgsign", "false")
	gitRun(cloneDir, "branch", branchName, "origin/"+branchName)

	gitRun(cloneDir, "checkout", "--orphan", "temp-orphan")
	gitRun(cloneDir, "rm", "-rf", ".")
	localDir := filepath.Join(cloneDir, "cc", "cccccccccc")
	require.NoError(t, os.MkdirAll(localDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"cccccccccccc"}`), 0o644))
	gitRun(cloneDir, "add", ".")
	gitRun(cloneDir, "commit", "-m", "Checkpoint: cccccccccccc")
	gitRun(cloneDir, "branch", "-f", branchName, "temp-orphan")
	gitRun(cloneDir, "checkout", "main")

	repo, err := git.PlainOpen(cloneDir)
	require.NoError(t, err)
	localRefBeforeFetch, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	require.NoError(t, err)
	staleOriginRef := plumbing.NewHashReference(
		plumbing.NewRemoteReferenceName("origin", branchName),
		localRefBeforeFetch.Hash(),
	)
	require.NoError(t, repo.Storer.SetReference(staleOriginRef))

	t.Chdir(cloneDir)

	err = fetchAndRebaseRefCommon(ctx, "file://"+bareDir, plumbing.NewBranchReferenceName(branchName))
	require.NoError(t, err)

	repo, err = git.PlainOpen(cloneDir)
	require.NoError(t, err)

	localRef, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	require.NoError(t, err)

	tipCommit, err := repo.CommitObject(localRef.Hash())
	require.NoError(t, err)
	require.Len(t, tipCommit.ParentHashes, 1)

	tree, err := tipCommit.Tree()
	require.NoError(t, err)

	entries := make(map[string]object.TreeEntry)
	require.NoError(t, checkpoint.FlattenTree(repo, tree, "", entries))
	assert.Contains(t, entries, "aa/aaaaaaaaaa/metadata.json", "remote checkpoint should be preserved")
	assert.Contains(t, entries, "cc/cccccccccc/metadata.json", "local checkpoint should be preserved")

	_, err = repo.Reference(plumbing.ReferenceName("refs/entire-fetch-tmp/"+branchName), true)
	assert.ErrorIs(t, err, plumbing.ErrReferenceNotFound, "temporary fetched ref should be cleaned up")
}

// TestFetchAndRebase_FlaggedOriginTarget_UsesTempRef verifies that enabling
// filtered_fetches for a normal remote-name target follows the temp-ref
// path and still cleans up after rebasing.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestFetchAndRebase_FlaggedOriginTarget_UsesTempRef(t *testing.T) {
	ctx := context.Background()
	testutil.IsolateGitConfigEnv(t)
	branchName := paths.MetadataBranchName

	bareDir := t.TempDir()
	setupDir := t.TempDir()
	gitRun := func(dir string, args ...string) {
		t.Helper()
		testutil.RunGit(t, dir, args...)
	}

	gitRun(bareDir, "init", "--bare", "-b", "main")
	gitRun(setupDir, "clone", bareDir, ".")
	gitRun(setupDir, "config", "user.email", "test@test.com")
	gitRun(setupDir, "config", "user.name", "Test User")
	gitRun(setupDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(setupDir, "README.md"), []byte("# Test"), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "init")
	gitRun(setupDir, "push", "origin", "main")

	gitRun(setupDir, "checkout", "--orphan", branchName)
	gitRun(setupDir, "rm", "-rf", ".")
	baseDir := filepath.Join(setupDir, "aa", "aaaaaaaaaa")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"aaaaaaaaaaaa"}`), 0o644))
	gitRun(setupDir, "add", ".")
	gitRun(setupDir, "commit", "-m", "Checkpoint: aaaaaaaaaaaa")
	gitRun(setupDir, "push", "origin", branchName)
	gitRun(setupDir, "checkout", "main")

	cloneDir := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, os.MkdirAll(cloneDir, 0o755))
	gitRun(cloneDir, "clone", bareDir, ".")
	gitRun(cloneDir, "config", "user.email", "test@test.com")
	gitRun(cloneDir, "config", "user.name", "Test User")
	gitRun(cloneDir, "config", "commit.gpgsign", "false")
	gitRun(cloneDir, "branch", branchName, "origin/"+branchName)

	gitRun(cloneDir, "checkout", "--orphan", "temp-orphan")
	gitRun(cloneDir, "rm", "-rf", ".")
	localDir := filepath.Join(cloneDir, "cc", "cccccccccc")
	require.NoError(t, os.MkdirAll(localDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "metadata.json"),
		[]byte(`{"checkpoint_id":"cccccccccccc"}`), 0o644))
	gitRun(cloneDir, "add", ".")
	gitRun(cloneDir, "commit", "-m", "Checkpoint: cccccccccccc")
	gitRun(cloneDir, "branch", "-f", branchName, "temp-orphan")
	gitRun(cloneDir, "checkout", "main")
	require.NoError(t, os.MkdirAll(filepath.Join(cloneDir, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(cloneDir, ".entire", "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"filtered_fetches": true}}`),
		0o644,
	))

	repo, err := git.PlainOpen(cloneDir)
	require.NoError(t, err)
	localRefBeforeFetch, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	require.NoError(t, err)
	staleOriginRef := plumbing.NewHashReference(
		plumbing.NewRemoteReferenceName("origin", branchName),
		localRefBeforeFetch.Hash(),
	)
	require.NoError(t, repo.Storer.SetReference(staleOriginRef))

	t.Chdir(cloneDir)
	paths.ClearWorktreeRootCache()

	err = fetchAndRebaseRefCommon(ctx, "origin", plumbing.NewBranchReferenceName(branchName))
	require.NoError(t, err)

	repo, err = git.PlainOpen(cloneDir)
	require.NoError(t, err)

	localRef, err := repo.Reference(plumbing.NewBranchReferenceName(branchName), true)
	require.NoError(t, err)

	tipCommit, err := repo.CommitObject(localRef.Hash())
	require.NoError(t, err)
	require.Len(t, tipCommit.ParentHashes, 1)

	tree, err := tipCommit.Tree()
	require.NoError(t, err)

	entries := make(map[string]object.TreeEntry)
	require.NoError(t, checkpoint.FlattenTree(repo, tree, "", entries))
	assert.Contains(t, entries, "aa/aaaaaaaaaa/metadata.json", "remote checkpoint should be preserved")
	assert.Contains(t, entries, "cc/cccccccccc/metadata.json", "local checkpoint should be preserved")

	_, err = repo.Reference(plumbing.ReferenceName("refs/entire-fetch-tmp/"+branchName), true)
	assert.ErrorIs(t, err, plumbing.ErrReferenceNotFound, "temporary fetched ref should be cleaned up")
}

// TestIsCheckpointRemoteCommitted verifies that the discoverability check reads
// the committed content of .entire/settings.json at HEAD, not just tracking status.
// Not parallel: uses t.Chdir().
func TestIsCheckpointRemoteCommitted(t *testing.T) {
	checkpointRemoteSettings := `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"org/checkpoints"}}}`

	t.Run("false when settings.json not committed", func(t *testing.T) {
		tmpDir := t.TempDir()
		testutil.InitRepo(t, tmpDir)
		testutil.WriteFile(t, tmpDir, "f.txt", "init")
		testutil.GitAdd(t, tmpDir, "f.txt")
		testutil.GitCommit(t, tmpDir, "init")

		// Create .entire/settings.json with checkpoint_remote but don't commit it
		entireDir := filepath.Join(tmpDir, ".entire")
		require.NoError(t, os.MkdirAll(entireDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"),
			[]byte(checkpointRemoteSettings), 0o644))

		t.Chdir(tmpDir)
		assert.False(t, isCheckpointRemoteCommitted(context.Background()))
	})

	t.Run("false when committed settings.json has no checkpoint_remote", func(t *testing.T) {
		tmpDir := t.TempDir()
		testutil.InitRepo(t, tmpDir)
		testutil.WriteFile(t, tmpDir, "f.txt", "init")
		testutil.GitAdd(t, tmpDir, "f.txt")
		testutil.GitCommit(t, tmpDir, "init")

		// Commit settings.json without checkpoint_remote
		entireDir := filepath.Join(tmpDir, ".entire")
		require.NoError(t, os.MkdirAll(entireDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(`{}`), 0o644))
		testutil.GitAdd(t, tmpDir, ".entire/settings.json")
		testutil.GitCommit(t, tmpDir, "add settings")

		t.Chdir(tmpDir)
		assert.False(t, isCheckpointRemoteCommitted(context.Background()))
	})

	t.Run("true when committed settings.json has checkpoint_remote", func(t *testing.T) {
		tmpDir := t.TempDir()
		testutil.InitRepo(t, tmpDir)
		testutil.WriteFile(t, tmpDir, "f.txt", "init")
		testutil.GitAdd(t, tmpDir, "f.txt")
		testutil.GitCommit(t, tmpDir, "init")

		// Commit settings.json with checkpoint_remote
		entireDir := filepath.Join(tmpDir, ".entire")
		require.NoError(t, os.MkdirAll(entireDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"),
			[]byte(checkpointRemoteSettings), 0o644))
		testutil.GitAdd(t, tmpDir, ".entire/settings.json")
		testutil.GitCommit(t, tmpDir, "add settings")

		t.Chdir(tmpDir)
		assert.True(t, isCheckpointRemoteCommitted(context.Background()))
	})

	t.Run("false when checkpoint_remote only in local changes", func(t *testing.T) {
		tmpDir := t.TempDir()
		testutil.InitRepo(t, tmpDir)
		testutil.WriteFile(t, tmpDir, "f.txt", "init")
		testutil.GitAdd(t, tmpDir, "f.txt")
		testutil.GitCommit(t, tmpDir, "init")

		// Commit settings.json without checkpoint_remote
		entireDir := filepath.Join(tmpDir, ".entire")
		require.NoError(t, os.MkdirAll(entireDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(`{}`), 0o644))
		testutil.GitAdd(t, tmpDir, ".entire/settings.json")
		testutil.GitCommit(t, tmpDir, "add settings without remote")

		// Now add checkpoint_remote locally but don't commit
		require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"),
			[]byte(checkpointRemoteSettings), 0o644))

		t.Chdir(tmpDir)
		assert.False(t, isCheckpointRemoteCommitted(context.Background()),
			"uncommitted checkpoint_remote should not count as discoverable")
	})

	t.Run("works from subdirectory", func(t *testing.T) {
		tmpDir := t.TempDir()
		testutil.InitRepo(t, tmpDir)
		testutil.WriteFile(t, tmpDir, "f.txt", "init")
		testutil.GitAdd(t, tmpDir, "f.txt")
		testutil.GitCommit(t, tmpDir, "init")

		entireDir := filepath.Join(tmpDir, ".entire")
		require.NoError(t, os.MkdirAll(entireDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"),
			[]byte(checkpointRemoteSettings), 0o644))
		testutil.GitAdd(t, tmpDir, ".entire/settings.json")
		testutil.GitCommit(t, tmpDir, "add settings")

		subDir := filepath.Join(tmpDir, "subdir")
		require.NoError(t, os.MkdirAll(subDir, 0o755))
		t.Chdir(subDir)
		assert.True(t, isCheckpointRemoteCommitted(context.Background()),
			"should detect committed checkpoint_remote from subdirectory")
	})
}

// TestPrintSettingsCommitHint verifies the hint only prints for URL targets
// when checkpoint_remote is not discoverable from committed settings, and only
// once per process via sync.Once.
// Not parallel: uses t.Chdir() and resets package-level settingsHintOnce.
func TestPrintSettingsCommitHint(t *testing.T) {
	checkpointRemoteSettings := `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"org/checkpoints"}}}`

	t.Run("no hint for non-URL target", func(t *testing.T) {
		settingsHintOnce = sync.Once{}

		tmpDir := t.TempDir()
		testutil.InitRepo(t, tmpDir)
		testutil.WriteFile(t, tmpDir, "f.txt", "init")
		testutil.GitAdd(t, tmpDir, "f.txt")
		testutil.GitCommit(t, tmpDir, "init")
		t.Chdir(tmpDir)

		old := os.Stderr
		r, w, err := os.Pipe()
		require.NoError(t, err)
		os.Stderr = w

		printSettingsCommitHint(context.Background(), "origin")

		w.Close()
		var buf bytes.Buffer
		if _, readErr := buf.ReadFrom(r); readErr != nil {
			t.Fatalf("read pipe: %v", readErr)
		}
		os.Stderr = old

		assert.Empty(t, buf.String(), "should not print hint for non-URL target")
	})

	t.Run("hint when checkpoint_remote not in committed settings", func(t *testing.T) {
		settingsHintOnce = sync.Once{}

		tmpDir := t.TempDir()
		testutil.InitRepo(t, tmpDir)
		testutil.WriteFile(t, tmpDir, "f.txt", "init")
		testutil.GitAdd(t, tmpDir, "f.txt")
		testutil.GitCommit(t, tmpDir, "init")

		// Create .entire/settings.json but don't commit it
		entireDir := filepath.Join(tmpDir, ".entire")
		require.NoError(t, os.MkdirAll(entireDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"),
			[]byte(checkpointRemoteSettings), 0o644))
		t.Chdir(tmpDir)

		old := os.Stderr
		r, w, err := os.Pipe()
		require.NoError(t, err)
		os.Stderr = w

		printSettingsCommitHint(context.Background(), "git@github.com:org/repo.git")

		w.Close()
		var buf bytes.Buffer
		if _, readErr := buf.ReadFrom(r); readErr != nil {
			t.Fatalf("read pipe: %v", readErr)
		}
		os.Stderr = old

		assert.Contains(t, buf.String(), "does not contain checkpoint_remote")
		assert.Contains(t, buf.String(), "entire.io will not be able to discover")
	})

	t.Run("hint when committed settings lacks checkpoint_remote", func(t *testing.T) {
		settingsHintOnce = sync.Once{}

		tmpDir := t.TempDir()
		testutil.InitRepo(t, tmpDir)
		testutil.WriteFile(t, tmpDir, "f.txt", "init")
		testutil.GitAdd(t, tmpDir, "f.txt")
		testutil.GitCommit(t, tmpDir, "init")

		// Commit settings.json without checkpoint_remote
		entireDir := filepath.Join(tmpDir, ".entire")
		require.NoError(t, os.MkdirAll(entireDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(`{}`), 0o644))
		testutil.GitAdd(t, tmpDir, ".entire/settings.json")
		testutil.GitCommit(t, tmpDir, "add settings")
		t.Chdir(tmpDir)

		old := os.Stderr
		r, w, err := os.Pipe()
		require.NoError(t, err)
		os.Stderr = w

		printSettingsCommitHint(context.Background(), "git@github.com:org/repo.git")

		w.Close()
		var buf bytes.Buffer
		if _, readErr := buf.ReadFrom(r); readErr != nil {
			t.Fatalf("read pipe: %v", readErr)
		}
		os.Stderr = old

		assert.Contains(t, buf.String(), "does not contain checkpoint_remote",
			"should warn when committed settings.json exists but lacks checkpoint_remote")
	})

	t.Run("no hint when checkpoint_remote is committed", func(t *testing.T) {
		settingsHintOnce = sync.Once{}

		tmpDir := t.TempDir()
		testutil.InitRepo(t, tmpDir)
		testutil.WriteFile(t, tmpDir, "f.txt", "init")
		testutil.GitAdd(t, tmpDir, "f.txt")
		testutil.GitCommit(t, tmpDir, "init")

		// Commit settings.json with checkpoint_remote
		entireDir := filepath.Join(tmpDir, ".entire")
		require.NoError(t, os.MkdirAll(entireDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"),
			[]byte(checkpointRemoteSettings), 0o644))
		testutil.GitAdd(t, tmpDir, ".entire/settings.json")
		testutil.GitCommit(t, tmpDir, "add settings with checkpoint remote")
		t.Chdir(tmpDir)

		old := os.Stderr
		r, w, err := os.Pipe()
		require.NoError(t, err)
		os.Stderr = w

		printSettingsCommitHint(context.Background(), "git@github.com:org/repo.git")

		w.Close()
		var buf bytes.Buffer
		if _, readErr := buf.ReadFrom(r); readErr != nil {
			t.Fatalf("read pipe: %v", readErr)
		}
		os.Stderr = old

		assert.Empty(t, buf.String(), "should not print hint when checkpoint_remote is committed")
	})

	t.Run("prints only once per process", func(t *testing.T) {
		settingsHintOnce = sync.Once{}

		tmpDir := t.TempDir()
		testutil.InitRepo(t, tmpDir)
		testutil.WriteFile(t, tmpDir, "f.txt", "init")
		testutil.GitAdd(t, tmpDir, "f.txt")
		testutil.GitCommit(t, tmpDir, "init")
		t.Chdir(tmpDir)

		old := os.Stderr
		r, w, err := os.Pipe()
		require.NoError(t, err)
		os.Stderr = w

		// Call twice — should only print once
		printSettingsCommitHint(context.Background(), "git@github.com:org/repo.git")
		printSettingsCommitHint(context.Background(), "git@github.com:org/repo.git")

		w.Close()
		var buf bytes.Buffer
		if _, readErr := buf.ReadFrom(r); readErr != nil {
			t.Fatalf("read pipe: %v", readErr)
		}
		os.Stderr = old

		count := bytes.Count(buf.Bytes(), []byte("does not contain checkpoint_remote"))
		assert.Equal(t, 1, count, "hint should print exactly once, got %d", count)
	})
}

// captureStderr redirects os.Stderr to a pipe and returns a function that restores
// stderr and returns the captured output. Must be called on the main goroutine
// (not parallel-safe). Uses t.Cleanup as a safety net to restore stderr and close
// pipe file descriptors if the test fails or panics before the returned function
// is called.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w

	// Safety net: restore stderr and close pipe ends on test failure/panic.
	// In the normal path the returned function handles cleanup first;
	// duplicate Close calls return an error that we intentionally ignore.
	t.Cleanup(func() {
		os.Stderr = old
		_ = w.Close()
		_ = r.Close()
	})

	return func() string {
		_ = w.Close()
		var buf bytes.Buffer
		_, readErr := buf.ReadFrom(r)
		require.NoError(t, readErr)
		_ = r.Close()
		os.Stderr = old
		return buf.String()
	}
}

// setupBareRemoteWithCheckpointBranch creates a work repo with a checkpoint branch
// and a bare remote that already has the branch pushed. Returns (workDir, bareDir).
// Caller must t.Chdir(workDir) before calling push functions.
func setupBareRemoteWithCheckpointBranch(t *testing.T) (string, string) {
	t.Helper()

	workDir := setupRepoWithCheckpointBranch(t)

	bareDir := t.TempDir()
	testutil.RunGit(t, bareDir, "init", "--bare")

	// Push the checkpoint branch to the bare remote
	testutil.RunGit(t, workDir, "push", bareDir, paths.MetadataBranchName)

	return workDir, bareDir
}

// TestDoPushRef_AlreadyUpToDate verifies that when the remote already has all
// commits, the output says "already up-to-date" instead of "done".
//
// Not parallel: uses t.Chdir() and os.Stderr redirection.
func TestDoPushRef_AlreadyUpToDate(t *testing.T) {
	workDir, bareDir := setupBareRemoteWithCheckpointBranch(t)
	t.Chdir(workDir)

	restore := captureStderr(t)
	delivered, moved, err := doPushRef(context.Background(), bareDir, plumbing.NewBranchReferenceName(paths.MetadataBranchName))
	output := restore()

	require.NoError(t, err)
	assert.True(t, delivered, "already up-to-date is delivered: the ref is on the target")
	assert.False(t, moved, "an up-to-date push moved nothing, so there is no push for the user's to race")
	assert.Contains(t, output, "already up-to-date", "should indicate nothing was pushed")
	assert.NotContains(t, output, " done", "should not say 'done' when nothing was pushed")
}

// TestDoPushRef_NewContent_SaysDone verifies that when there are new commits
// to push, the output says "done".
//
// Not parallel: uses t.Chdir() and os.Stderr redirection.
func TestDoPushRef_NewContent_SaysDone(t *testing.T) {
	workDir := setupRepoWithCheckpointBranch(t)

	// Create a bare remote with no checkpoint branch yet
	bareDir := t.TempDir()
	testutil.RunGit(t, bareDir, "init", "--bare")

	t.Chdir(workDir)

	restore := captureStderr(t)
	delivered, moved, err := doPushRef(context.Background(), bareDir, plumbing.NewBranchReferenceName(paths.MetadataBranchName))
	output := restore()

	require.NoError(t, err)
	assert.True(t, delivered, "a fresh push reports delivery")
	assert.True(t, moved, "a fresh push moved the ref")
	assert.Contains(t, output, " done", "should say 'done' when new content was pushed")
	assert.NotContains(t, output, "already up-to-date", "should not say 'already up-to-date' when content was pushed")
}

func TestParsePushResult(t *testing.T) {
	t.Parallel()

	const ref = "refs/heads/entire/checkpoints/v1:refs/heads/entire/checkpoints/v1"
	cases := []struct {
		name     string
		output   string
		upToDate bool
		updated  bool
	}{
		{"up to date", "To ../a.git\n=\t" + ref + "\t[up to date]\nDone\n", true, false},
		{"new branch", "To ../a.git\n*\t" + ref + "\t[new branch]\nDone\n", false, true},
		{"fast-forward", "To ../a.git\n \t" + ref + "\tabc1234..def5678\nDone\n", false, true},
		{"forced", "To ../a.git\n+\t" + ref + "\tabc1234...def5678 (forced update)\nDone\n", false, true},
		{"rejected", "To ../a.git\n!\t" + ref + "\t[rejected] (non-fast-forward)\nDone\n", false, false},
		// Two push URLs, one already current and one new: git push prints a
		// block per destination, and the second one took the ref.
		{
			"several destinations, one moved",
			"warning: push negotiation failed; proceeding anyway with push\n" +
				"To ../a.git\n=\t" + ref + "\t[up to date]\nDone\n" +
				"To ../b.git\n*\t" + ref + "\t[new branch]\nDone\n",
			false, true,
		},
		// The first push URL took the ref and the second refused it: the
		// push failed, but one destination has just received it.
		{
			"several destinations, one moved and one refused",
			"To ../a.git\n*\t" + ref + "\t[new branch]\nDone\n" +
				"To ../b.git\n!\t" + ref + "\t[rejected] (fetch first)\nDone\n",
			false, true,
		},
		{"no status line", "Everything up-to-date\n", false, false},
		{"windows line endings", "To ../a.git\r\n=\t" + ref + "\t[up to date]\r\nDone\r\n", true, false},
	}
	for _, tc := range cases {
		got := parsePushResult(tc.output)
		assert.Equal(t, tc.upToDate, got.upToDate, "%s: upToDate", tc.name)
		assert.Equal(t, tc.updated, got.updated, "%s: updated", tc.name)
	}
}

// TestDoPushRef_SeveralPushURLs_OneMoved: a remote with several push URLs
// pushes to each, and a ref that was new on any of them moved, even when the
// first one reports it up to date.
//
// Not parallel: uses t.Chdir() and os.Stderr redirection.
func TestDoPushRef_SeveralPushURLs_OneMoved(t *testing.T) {
	workDir, current := setupBareRemoteWithCheckpointBranch(t)
	empty := t.TempDir()
	testutil.RunGit(t, empty, "init", "--bare")
	testutil.RunGit(t, workDir, "remote", "add", "origin", current)
	testutil.RunGit(t, workDir, "remote", "set-url", "--add", "--push", "origin", current)
	testutil.RunGit(t, workDir, "remote", "set-url", "--add", "--push", "origin", empty)
	t.Chdir(workDir)

	restore := captureStderr(t)
	delivered, moved, err := doPushRef(context.Background(), "origin", plumbing.NewBranchReferenceName(paths.MetadataBranchName))
	output := restore()

	require.NoError(t, err, output)
	assert.True(t, delivered)
	assert.True(t, moved, "the second push URL took the ref: %s", output)
	testutil.RunGit(t, empty, "show-ref", "--verify", "refs/heads/"+paths.MetadataBranchName)
}

// TestDoPushRef_SeveralPushURLs_PartialFailure: git pushes to a remote's push
// URLs in turn, so a later one failing does not undo a push an earlier one
// took. That push still moved the ref, even though delivery failed.
//
// Not parallel: uses t.Chdir() and os.Stderr redirection.
func TestDoPushRef_SeveralPushURLs_PartialFailure(t *testing.T) {
	workDir, current := setupBareRemoteWithCheckpointBranch(t)
	empty := t.TempDir()
	testutil.RunGit(t, empty, "init", "--bare")
	missing := filepath.Join(t.TempDir(), "missing.git")
	testutil.RunGit(t, workDir, "remote", "add", "origin", current)
	testutil.RunGit(t, workDir, "remote", "set-url", "--add", "--push", "origin", empty)
	testutil.RunGit(t, workDir, "remote", "set-url", "--add", "--push", "origin", missing)
	t.Chdir(workDir)

	restore := captureStderr(t)
	delivered, moved, err := doPushRef(context.Background(), "origin", plumbing.NewBranchReferenceName(paths.MetadataBranchName))
	output := restore()

	require.NoError(t, err, "a failed checkpoint push never fails the user's push")
	assert.False(t, delivered, "one push URL refused the ref: %s", output)
	assert.True(t, moved, "the first push URL took the ref before the second failed: %s", output)
	testutil.RunGit(t, empty, "show-ref", "--verify", "refs/heads/"+paths.MetadataBranchName)
}

func TestIsProtectedRefRejection(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		output string
		want   bool
	}{
		"GH013 marker":           {"remote: error: GH013: Repository rule violations found", true},
		"cannot update phrase":   {"remote: error: Cannot update this protected ref.", true},
		"legacy hook declined":   {"! [remote rejected] main -> main (protected branch hook declined)", true},
		"plain non-fast-forward": {"! [rejected] v1 -> v1 (non-fast-forward)", false},
		"empty":                  {"", false},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, isProtectedRefRejection(tc.output))
		})
	}
}

func TestClassifyPushOutput(t *testing.T) {
	t.Parallel()

	t.Run("protected-ref wins over 'rejected' keyword", func(t *testing.T) {
		t.Parallel()
		output := "remote: error: GH013\n! [remote rejected] v1 -> v1"

		var perr *protectedRefError
		require.ErrorAs(t, classifyPushOutput(output), &perr)
		assert.Equal(t, output, perr.output)
	})

	t.Run("non-fast-forward maps to NFF error", func(t *testing.T) {
		t.Parallel()
		err := classifyPushOutput("! [rejected] v1 -> v1 (non-fast-forward)")

		var perr *protectedRefError
		assert.NotErrorAs(t, err, &perr)
		require.ErrorIs(t, err, errNonFastForward)
		assert.EqualError(t, err, "non-fast-forward")
	})

	t.Run("fetch-first maps to NFF error", func(t *testing.T) {
		t.Parallel()
		err := classifyPushOutput("!\trefs/heads/main:refs/heads/main\t[rejected] (fetch first)")

		assert.ErrorIs(t, err, errNonFastForward)
	})

	t.Run("generic rejected output stays generic", func(t *testing.T) {
		t.Parallel()
		err := classifyPushOutput("remote: rejected credentials")

		require.Error(t, err)
		require.NotErrorIs(t, err, errNonFastForward)
		assert.ErrorContains(t, err, "push failed: remote: rejected credentials")
	})

	t.Run("other output is wrapped as push failed", func(t *testing.T) {
		t.Parallel()
		err := classifyPushOutput("fatal: Could not resolve host")
		assert.ErrorContains(t, err, "push failed: fatal: Could not resolve host")
	})

	t.Run("empty output preserves push error", func(t *testing.T) {
		t.Parallel()
		pushErr := errors.New("exit status 128")
		err := classifyPushFailure(context.Background(), "", pushErr)

		require.Error(t, err)
		require.ErrorIs(t, err, pushErr)
		assert.ErrorContains(t, err, "push failed")
	})
}

func TestPrintProtectedRefBlock(t *testing.T) {
	t.Parallel()

	t.Run("remote-name target", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		printProtectedRefBlock(&buf, "entire/checkpoints/v1", "origin")

		out := buf.String()
		for _, want := range []string{"BLOCKED", "entire/checkpoints/v1", "e.g. GH013", "entire/*", "checkpoints are saved locally", "checkpoint_remote"} {
			assert.Contains(t, out, want)
		}
		banner := strings.Repeat("=", 20)
		assert.GreaterOrEqual(t, strings.Count(out, banner), 2, "block must be bracketed by banner lines")
	})

	t.Run("URL target is masked", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		printProtectedRefBlock(&buf, "entire/checkpoints/v1", "git@github.com:org/repo.git")

		out := buf.String()
		assert.Contains(t, out, displayPushTarget("git@github.com:org/repo.git"))
		assert.NotContains(t, out, "git@github.com:org/repo.git")
	})
}

func TestPrintNonInteractiveSSHAuthHint(t *testing.T) {
	// Reset the once for this test process isolation: reassign the sync.Once.
	sshAuthHintOnce = sync.Once{}

	var buf bytes.Buffer
	old := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	printNonInteractiveSSHAuthHint()
	printNonInteractiveSSHAuthHint() // second call must be a no-op
	require.NoError(t, w.Close())
	os.Stderr = old
	_, copyErr := io.Copy(&buf, r)
	require.NoError(t, copyErr)
	out := buf.String()
	assert.Contains(t, out, "ssh-add")
	assert.Contains(t, out, "Checkpoint push skipped")
	assert.Equal(t, 1, strings.Count(out, "Checkpoint push skipped"), "hint must print once")
}

func TestNonInteractiveSSHAuthFailure(t *testing.T) {
	t.Parallel()
	authErr := errors.New("permission denied (publickey)")
	ctx := remote.WithNonInteractiveSSH(context.Background())
	assert.True(t, nonInteractiveSSHAuthFailure(ctx, authErr))
	assert.False(t, nonInteractiveSSHAuthFailure(context.Background(), authErr),
		"interactive context must not treat auth errors as BatchMode hints")
	assert.False(t, nonInteractiveSSHAuthFailure(ctx, errors.New("non-fast-forward")))
	assert.False(t, nonInteractiveSSHAuthFailure(ctx, nil))
}

// Not parallel: uses t.Chdir() (required for OpenRepository in fetchAndRebaseRefCommon).
func TestFetchAndRebaseRefCommon_DeepFetchesWhenShallowHistoryHidesTheMergeBase(t *testing.T) {
	cloneDir := cloneWithShallowHiddenMergeBase(t)
	t.Chdir(cloneDir)
	paths.ClearWorktreeRootCache()
	ref := metadataLocalRef()

	require.NoError(t, fetchAndRebaseRefCommon(t.Context(), "origin", ref))

	assert.Equal(t,
		strings.TrimSpace(testutil.RunGit(t, cloneDir, "rev-parse", metadataOriginRemoteRef().String())),
		strings.TrimSpace(testutil.RunGit(t, cloneDir, "rev-parse", ref.String())),
		"the deep fetch reveals the merge base, so the local ref fast-forwards to the teammate's update")
}

// Not parallel: uses t.Chdir() (required for OpenRepository in fetchAndRebaseRefCommon).
func TestFetchAndRebaseRefCommon_StillRefusesWhenOnlyLocalHistoryIsCutOff(t *testing.T) {
	cloneDir, bareDir := cloneWithLocalTipShallowBoundary(t)
	t.Chdir(cloneDir)
	paths.ClearWorktreeRootCache()
	ref := metadataLocalRef()
	before := strings.TrimSpace(testutil.RunGit(t, cloneDir, "rev-parse", ref.String()))

	err := fetchAndRebaseRefCommon(t.Context(), "origin", ref)

	require.ErrorIs(t, err, errShallowHidesMergeBase)
	// A hand-run fetch skips Entire's token header and SSH handling, and a URL
	// can carry credentials, so the message names neither.
	assert.NotContains(t, err.Error(), "git fetch")
	assert.NotContains(t, err.Error(), bareDir)
	assert.Equal(t, before, strings.TrimSpace(testutil.RunGit(t, cloneDir, "rev-parse", ref.String())),
		"refusal must not rewrite the local ref")
}

// beforePush runs before an upload starts, so a notice it prints is read
// before data leaves; a ref with nothing to upload never runs it.
//
// Not parallel: uses t.Chdir() (required for OpenRepository).
func TestPushRefIfNeeded_BeforePushRunsOnlyBeforeAnUpload(t *testing.T) {
	ctx := context.Background()
	tmpDir := setupRepoWithCheckpointBranch(t)
	bareDir := t.TempDir()
	testutil.RunGit(t, bareDir, "init", "--bare")
	t.Chdir(tmpDir)

	missing := plumbing.ReferenceName("refs/entire/checkpoints/absent")
	_, _, err := pushRefIfNeeded(ctx, bareDir, missing, func() { t.Fatal("beforePush ran for a ref that does not exist") })
	require.NoError(t, err)

	ref := plumbing.NewBranchReferenceName(paths.MetadataBranchName)
	ranBeforeUpload := false
	delivered, _, err := pushRefIfNeeded(ctx, bareDir, ref, func() {
		out := strings.TrimSpace(testutil.RunGit(t, bareDir, "for-each-ref", ref.String()))
		ranBeforeUpload = out == ""
	})
	require.NoError(t, err)
	require.True(t, delivered)
	assert.True(t, ranBeforeUpload, "beforePush must run before the ref reaches the remote")
}
