package strategy

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sha256RepoWithSHA1Remote is a SHA-256 work repository with a checkpoint
// branch and two checkpoint refs, and an empty SHA-1 bare remote.
func sha256RepoWithSHA1Remote(t *testing.T) (workDir, bareDir string, refs []plumbing.ReferenceName) {
	t.Helper()
	workDir = t.TempDir()
	testutil.RunGit(t, workDir, "init", "--object-format=sha256")
	testutil.RunGit(t, workDir, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init")
	testutil.RunGit(t, workDir, "branch", paths.MetadataBranchName)
	for _, cid := range []string{"000000000001", "000000000002"} {
		ref := mustRefName(t, id.MustCheckpointID(cid))
		testutil.RunGit(t, workDir, "update-ref", ref.String(), "HEAD")
		refs = append(refs, ref)
	}
	bareDir = t.TempDir()
	testutil.RunGit(t, bareDir, "init", "--bare", "--object-format=sha1")
	return workDir, bareDir, refs
}

// Not parallel: uses t.Chdir() and os.Stderr redirection.
func TestDoPushRef_FormatMismatchWarnsOnceThenSkips(t *testing.T) {
	workDir, bareDir, _ := sha256RepoWithSHA1Remote(t)
	t.Chdir(workDir)
	branch := plumbing.NewBranchReferenceName(paths.MetadataBranchName)

	restore := captureStderr(t)
	delivered, err := doPushRef(context.Background(), bareDir, branch)
	first := restore()
	require.NoError(t, err, "a format mismatch must not fail the user's push")
	assert.False(t, delivered)
	assert.Contains(t, first, "uses sha1 and this repository uses sha256, so git cannot push between them")
	assert.NotContains(t, first, "Syncing", "fetch and rebase cannot fix a format mismatch")

	restore = captureStderr(t)
	delivered, err = doPushRef(context.Background(), bareDir, branch)
	second := restore()
	require.NoError(t, err)
	assert.False(t, delivered)
	assert.Empty(t, second, "a recorded mismatch is not reported again")
}

// Not parallel: uses t.Chdir().
func TestPushRefChunks_FormatMismatchStopsTheBatch(t *testing.T) {
	workDir, bareDir, refs := sha256RepoWithSHA1Remote(t)
	t.Chdir(workDir)
	pushes := make([]checkpointRefPush, 0, len(refs))
	for _, ref := range refs {
		pushes = append(pushes, checkpointRefPush{name: ref, hash: plumbing.NewHash(revParse(t, workDir, ref.String()))})
	}

	res := pushRefChunks(t.Context(), bareDir, pushes, 1, func([]checkpointRefPush) {
		t.Error("nothing can land on a remote in another format")
	})

	assert.True(t, res.formatMismatch)
	assert.Len(t, res.failed, 1)
	assert.Len(t, res.untried, 1, "the next chunk would be refused the same way")
}

// Not parallel: uses t.Chdir() and os.Stderr redirection.
func TestFormatMismatchRecordIsClearedByACheck(t *testing.T) {
	workDir, bareDir, _ := sha256RepoWithSHA1Remote(t)
	t.Chdir(workDir)
	testutil.RunGit(t, workDir, "remote", "add", "checkpoints", bareDir)

	restore := captureStderr(t)
	reportFormatMismatch(t.Context(), "checkpoints")
	restore()
	assert.True(t, mismatchRecorded(t, "checkpoints"))
	assert.True(t, mismatchRecorded(t, bareDir), "a remote name and its URL are one destination")

	require.NoError(t, ClearCheckpointFormatMismatch(t.Context(), "checkpoints"))
	assert.False(t, mismatchRecorded(t, "checkpoints"))
}

// Not parallel: uses t.Chdir() and os.Stderr redirection.
func TestFormatMismatchRecordFollowsThePushURL(t *testing.T) {
	workDir, bareDir, _ := sha256RepoWithSHA1Remote(t)
	t.Chdir(workDir)
	fetch := t.TempDir()
	testutil.RunGit(t, fetch, "init", "--bare", "--object-format=sha256")
	testutil.RunGit(t, workDir, "remote", "add", "fork", fetch)
	testutil.RunGit(t, workDir, "remote", "set-url", "--push", "fork", bareDir)

	restore := captureStderr(t)
	reportFormatMismatch(t.Context(), "fork")
	restore()
	assert.True(t, mismatchRecorded(t, bareDir), "the record names the URL the push went to")
	assert.False(t, mismatchRecorded(t, fetch))

	sha256Push := t.TempDir()
	testutil.RunGit(t, sha256Push, "init", "--bare", "--object-format=sha256")
	testutil.RunGit(t, workDir, "remote", "set-url", "--push", "fork", sha256Push)
	assert.False(t, mismatchRecorded(t, "fork"), "a new push URL is a new destination")
}

func mismatchRecorded(t *testing.T, target string) bool {
	t.Helper()
	recorded, _ := formatMismatchRecorded(t.Context(), target)
	return recorded
}

// Not parallel: uses t.Chdir() and os.Stderr redirection.
func TestDoPushRef_FormatMismatchOnALaterPushURLKeepsPushingToTheEarlierOnes(t *testing.T) {
	workDir, sha1Bare, _ := sha256RepoWithSHA1Remote(t)
	t.Chdir(workDir)
	sha256Bare := t.TempDir()
	testutil.RunGit(t, sha256Bare, "init", "--bare", "--object-format=sha256")
	testutil.RunGit(t, workDir, "remote", "add", "both", sha256Bare)
	testutil.RunGit(t, workDir, "remote", "set-url", "--add", "--push", "both", sha256Bare)
	testutil.RunGit(t, workDir, "remote", "set-url", "--add", "--push", "both", sha1Bare)
	branch := plumbing.NewBranchReferenceName(paths.MetadataBranchName)

	restore := captureStderr(t)
	_, err := doPushRef(context.Background(), "both", branch)
	first := restore()
	require.NoError(t, err)
	assert.Contains(t, first, "so git cannot push between them")
	assert.Contains(t, first, "only the URLs before it receive checkpoints")
	assert.Equal(t, revParse(t, workDir, branch.String()), revParse(t, sha256Bare, branch.String()))

	next := strings.TrimSpace(testutil.RunGit(t, workDir, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"commit-tree", "-m", "next", "-p", branch.String(), branch.String()+"^{tree}"))
	testutil.RunGit(t, workDir, "update-ref", branch.String(), next)

	restore = captureStderr(t)
	_, err = doPushRef(context.Background(), "both", branch)
	second := restore()
	require.NoError(t, err)
	assert.NotContains(t, second, "cannot push between them", "a recorded mismatch is not reported again")
	assert.Equal(t, next, revParse(t, sha256Bare, branch.String()), "the URL in the right format still receives checkpoints")
}

// Not parallel: uses t.Chdir() and os.Stderr redirection.
func TestFormatMismatchRecordLapsesAndASuccessfulPushDropsIt(t *testing.T) {
	workDir, bareDir, _ := sha256RepoWithSHA1Remote(t)
	t.Chdir(workDir)
	branch := plumbing.NewBranchReferenceName(paths.MetadataBranchName)

	restore := captureStderr(t)
	reportFormatMismatch(t.Context(), bareDir)
	restore()
	require.True(t, mismatchRecorded(t, bareDir))

	require.NoError(t, os.RemoveAll(bareDir))
	testutil.RunGit(t, t.TempDir(), "init", "--bare", "--object-format=sha256", bareDir)
	restore = captureStderr(t)
	delivered, err := doPushRef(context.Background(), bareDir, branch)
	restore()
	require.NoError(t, err)
	assert.False(t, delivered, "a fresh record still skips the destination")

	root, f := loadFormatMismatches(t.Context())
	require.NotNil(t, root)
	for key, entry := range f.Destinations {
		entry.RecordedAt = time.Now().Add(-formatMismatchRetryAfter - time.Minute)
		f.Destinations[key] = entry
	}
	data, err := json.Marshal(f)
	require.NoError(t, err)
	require.NoError(t, jsonutil.WriteFileAtomicIn(root, formatMismatchFileName, data, 0o600))
	_, stored := loadFormatMismatches(t.Context())
	require.Len(t, stored.Destinations, 1, "the backdated entry is on disk, so the read-time check decides")
	assert.False(t, mismatchRecorded(t, bareDir), "a record lapses after formatMismatchRetryAfter")

	restore = captureStderr(t)
	delivered, err = doPushRef(context.Background(), bareDir, branch)
	restore()
	require.NoError(t, err)
	assert.True(t, delivered, "the retry reaches the recreated destination")
	_, f = loadFormatMismatches(t.Context())
	assert.Empty(t, f.Destinations, "a successful push drops the record")
}

// Not parallel: uses t.Chdir() and os.Stderr redirection.
func TestDoPushRef_FormatMismatchOnTheFirstPushURLStopsTheRest(t *testing.T) {
	workDir, sha1Bare, _ := sha256RepoWithSHA1Remote(t)
	t.Chdir(workDir)
	sha256Bare := t.TempDir()
	testutil.RunGit(t, sha256Bare, "init", "--bare", "--object-format=sha256")
	testutil.RunGit(t, workDir, "remote", "add", "both", sha256Bare)
	testutil.RunGit(t, workDir, "remote", "set-url", "--add", "--push", "both", sha1Bare)
	testutil.RunGit(t, workDir, "remote", "set-url", "--add", "--push", "both", sha256Bare)
	branch := plumbing.NewBranchReferenceName(paths.MetadataBranchName)

	restore := captureStderr(t)
	_, err := doPushRef(context.Background(), "both", branch)
	out := restore()
	require.NoError(t, err)
	assert.Contains(t, out, "only the URLs before it receive checkpoints")
	revErr := exec.CommandContext(t.Context(), "git", "-C", sha256Bare, "rev-parse", "--verify", "-q", branch.String()).Run()
	assert.Error(t, revErr, "git stops at the first URL it cannot push to")
}
