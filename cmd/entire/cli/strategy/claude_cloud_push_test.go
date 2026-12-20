package strategy

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/cloudsession"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// Not parallel: sets process env and uses t.Chdir.
func TestPushCheckpointPrimary_ClaudeCloud(t *testing.T) {
	dir, _, _ := initCountTestRepo(t)
	writeGitRefsBackendSetting(t, dir)
	t.Setenv(settings.EnvCheckpointsPrimary, "")
	t.Chdir(dir)
	ctx := context.Background()

	isRefs, cloud := pushCheckpointPrimary(ctx)
	assert.True(t, isRefs)
	assert.False(t, cloud)

	t.Setenv(cloudsession.EnvRemote, "true")
	isRefs, cloud = pushCheckpointPrimary(ctx)
	assert.False(t, isRefs, "the cloud session pushes the v1 branch")
	assert.True(t, cloud)
}

// Not parallel: uses t.Chdir.
func TestWarnQueuedRefsUndeliverableInClaudeCloud(t *testing.T) {
	dir, _, _ := initCountTestRepo(t)
	t.Chdir(dir)
	ctx := context.Background()

	var out bytes.Buffer
	warnQueuedRefsUndeliverableInClaudeCloud(ctx, &out)
	assert.Empty(t, out.String(), "an empty queue says nothing")

	const ref = "refs/entire/checkpoints/01/KVBJCWYA4YW6J5M9GP655HZN"
	require.NoError(t, checkpoint.NewPushQueue(filepath.Join(dir, ".git")).EnqueueEntry(
		checkpoint.PushQueueEntry{Ref: plumbing.ReferenceName(ref)}))

	warnQueuedRefsUndeliverableInClaudeCloud(ctx, &out)
	assert.Contains(t, out.String(), "1 checkpoint ref(s) stay queued")
	assert.Contains(t, out.String(), "refs/entire/*")
}
