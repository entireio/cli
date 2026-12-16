package remote

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

const formatTestRef = plumbing.ReferenceName("refs/entire/checkpoints/Z9/01KVBJCWYA4YW6J5M9GP655HZ9")

// repoWithCheckpointRef is a bare repository in format that holds
// formatTestRef. It returns the bare's path and the ref's commit id.
func repoWithCheckpointRef(t *testing.T, format string) (string, string) {
	t.Helper()
	src := t.TempDir()
	testutil.RunGit(t, src, "init", "--object-format="+format)
	testutil.RunGit(t, src, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init")
	head := strings.TrimSpace(testutil.RunGit(t, src, "rev-parse", "HEAD"))
	bare := t.TempDir()
	testutil.RunGit(t, bare, "init", "--bare", "--object-format="+format)
	testutil.RunGit(t, src, "push", "--quiet", bare, head+":"+formatTestRef.String())
	return bare, head
}

func TestFetchReportsObjectFormatMismatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		local, remote, protocol string
	}{
		{local: "sha256", remote: "sha1", protocol: "2"},
		{local: "sha1", remote: "sha256", protocol: "2"},
		{local: "sha256", remote: "sha1", protocol: "0"},
		{local: "sha1", remote: "sha256", protocol: "0"},
	}
	for _, tc := range cases {
		t.Run(tc.local+" from "+tc.remote+" over v"+tc.protocol, func(t *testing.T) {
			t.Parallel()
			bare, _ := repoWithCheckpointRef(t, tc.remote)
			work := t.TempDir()
			testutil.RunGit(t, work, "init", "--object-format="+tc.local)
			testutil.RunGit(t, work, "config", "protocol.version", tc.protocol)

			_, err := Fetch(t.Context(), FetchOptions{
				Remote:   bare,
				RefSpecs: []string{"+" + formatTestRef.String() + ":" + formatTestRef.String()},
				NoTags:   true,
				NoFilter: true,
				Dir:      work,
			})
			require.Error(t, err)
			assert.True(t, IsObjectFormatMismatch(err), "git's refusal %v", err)
			assert.Contains(t, err.Error(), "uses "+tc.remote+" and this repository uses "+tc.local+", so git cannot fetch between them")
		})
	}
}

// Not parallel: FetchBlobs runs in the current directory.
func TestFetchBlobsReportsObjectFormatMismatch(t *testing.T) {
	bare, _ := repoWithCheckpointRef(t, "sha1")
	work := t.TempDir()
	testutil.RunGit(t, work, "init", "--object-format=sha256")
	t.Chdir(work)

	err := FetchBlobs(t.Context(), bare, []string{strings.Repeat("1", 64)})
	require.Error(t, err)
	assert.True(t, IsObjectFormatMismatch(err), "git's refusal %v", err)
	assert.Contains(t, err.Error(), "uses sha1 and this repository uses sha256, so git cannot fetch between them")
}

// mismatchedCandidatesFixture is a sha1 work repository with two read
// candidates. upstream is a sha256 bare that holds the ref. origin is a sha1
// bare that holds it only when refOnOrigin is set.
func mismatchedCandidatesFixture(t *testing.T, refOnOrigin bool) (string, string) {
	t.Helper()
	testutil.IsolateGitConfigEnv(t)
	upstream, _ := repoWithCheckpointRef(t, "sha256")
	var origin, originHash string
	if refOnOrigin {
		origin, originHash = repoWithCheckpointRef(t, "sha1")
	} else {
		origin = t.TempDir()
		testutil.RunGit(t, origin, "init", "--bare", "--object-format=sha1")
	}
	work := t.TempDir()
	testutil.InitRepo(t, work)
	testutil.AddRemote(t, work, "upstream", upstream)
	testutil.AddRemote(t, work, "origin", origin)
	t.Chdir(work)
	return work, originHash
}

// A candidate in the other object format can never hold this repository's
// checkpoints, so it does not stop a later candidate from serving the ref.
func TestFetchCheckpointRefFrom_MismatchedCandidateLetsNextServe(t *testing.T) {
	work, originHash := mismatchedCandidatesFixture(t, true)

	require.NoError(t, FetchCheckpointRefFrom(context.Background(), formatTestRef, []string{"upstream", "origin"}, nil))
	assert.Equal(t, originHash, localRefHash(t, work, formatTestRef))
}

// A mismatch is not absence: callers must not route a backfill elsewhere on
// the strength of it.
func TestFetchCheckpointRefFrom_MismatchIsNotAbsence(t *testing.T) {
	for _, candidates := range [][]string{{"upstream"}, {"upstream", "origin"}} {
		t.Run(strings.Join(candidates, ","), func(t *testing.T) {
			work, _ := mismatchedCandidatesFixture(t, false)

			err := FetchCheckpointRefFrom(context.Background(), formatTestRef, candidates, nil)
			require.Error(t, err)
			require.NotErrorIs(t, err, plumbing.ErrReferenceNotFound)
			assert.True(t, IsObjectFormatMismatch(err), "error %v", err)
			assert.Contains(t, err.Error(), "uses sha256 and this repository uses sha1, so git cannot fetch between them")

			_, revErr := exec.CommandContext(t.Context(), "git", "-C", work, "rev-parse", "--verify", formatTestRef.String()).Output()
			assert.Error(t, revErr)
		})
	}
}
