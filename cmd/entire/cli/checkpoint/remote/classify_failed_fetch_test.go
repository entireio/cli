package remote

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errTestFetch = errors.New("git fetch: exit status 128")

func TestClassifyFailedRefFetch_RemoteWithoutRefIsAbsence(t *testing.T) {
	_, ref := checkpointRefFixture(t, false)

	err := ClassifyFailedRefFetch(context.Background(), originRemote, ref, errTestFetch)
	require.ErrorIs(t, err, plumbing.ErrReferenceNotFound)
}

func TestClassifyFailedRefFetch_RemoteWithRefKeepsFetchError(t *testing.T) {
	_, ref := checkpointRefFixture(t, true)

	err := ClassifyFailedRefFetch(context.Background(), originRemote, ref, errTestFetch)
	require.ErrorIs(t, err, errTestFetch)
	require.NotErrorIs(t, err, plumbing.ErrReferenceNotFound)
}

func TestClassifyFailedRefFetch_UnreadableRemoteKeepsFetchError(t *testing.T) {
	workDir, ref := checkpointRefFixture(t, false)
	out, err := exec.CommandContext(t.Context(), "git", "-C", workDir, "remote", "set-url", originRemote, filepath.Join(workDir, "nonexistent-remote")).CombinedOutput()
	require.NoError(t, err, "%s", out)

	err = ClassifyFailedRefFetch(context.Background(), originRemote, ref, errTestFetch)
	require.ErrorIs(t, err, errTestFetch)
	require.NotErrorIs(t, err, plumbing.ErrReferenceNotFound)
}

// A remote that hangs must not hold the check for another full fetch window.
//
// Not parallel: sets failedFetchProbeBudget and env vars.
func TestClassifyFailedRefFetch_HangingRemoteIsBoundedByTheProbeBudget(t *testing.T) {
	target := fakeSSH(t, "exec sleep 600\n")
	orig := failedFetchProbeBudget
	failedFetchProbeBudget = 500 * time.Millisecond
	t.Cleanup(func() { failedFetchProbeBudget = orig })

	start := time.Now()
	err := ClassifyFailedRefFetch(context.Background(), target, plumbing.ReferenceName("refs/heads/entire/checkpoints/v1"), errTestFetch)
	require.ErrorIs(t, err, errTestFetch)
	assert.Less(t, time.Since(start), 30*time.Second)
}

// A fetch that stalled or ran out of time already showed the remote hangs, and
// one that ssh refused already showed it cannot be read, so the check is skipped
// rather than paying for another connection (and another key prompt).
//
// Not parallel: sets env vars.
func TestClassifyFailedRefFetch_SkipsTheProbeWhenTheFetchAlreadyAnswered(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "dialed")
	target := fakeSSH(t, fmt.Sprintf("touch %q\nexit 255\n", marker))
	ref := plumbing.ReferenceName("refs/heads/entire/checkpoints/v1")

	for _, fetchErr := range []error{
		fmt.Errorf("fetch: %w", ErrFetchStalled),
		fmt.Errorf("fetch: %w", context.DeadlineExceeded),
		errors.New("fetch from origin: git@example.invalid: Permission denied (publickey)"),
	} {
		err := ClassifyFailedRefFetch(context.Background(), target, ref, fetchErr)
		require.ErrorIs(t, err, fetchErr)
		_, statErr := os.Stat(marker)
		require.True(t, os.IsNotExist(statErr), "the check must not dial the remote after %v", fetchErr)
	}
}
