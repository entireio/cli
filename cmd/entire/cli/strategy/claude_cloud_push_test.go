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
func TestCheckpointPrimary_ClaudeCloud(t *testing.T) {
	dir, _, _ := initCountTestRepo(t)
	writeGitRefsBackendSetting(t, dir)
	t.Setenv(settings.EnvCheckpointsPrimary, "")
	t.Chdir(dir)
	ctx := context.Background()

	assert.True(t, resolvePushSettings(ctx, "origin").primaryIsRefs)
	assert.False(t, resolvePushSettings(ctx, "origin").claudeCloudBranch)

	t.Setenv(cloudsession.EnvRemote, "true")
	ps := resolvePushSettings(ctx, "origin")
	assert.False(t, ps.primaryIsRefs, "the cloud session pushes the v1 branch")
	assert.True(t, ps.claudeCloudBranch)
}

// Not parallel: uses t.Chdir.
func TestWarnQueuedRefsUndeliverableInClaudeCloud(t *testing.T) {
	dir, _, _ := initCountTestRepo(t)
	t.Chdir(dir)
	ctx := context.Background()

	cloud := pushSettings{claudeCloudBranch: true}
	var out bytes.Buffer
	warnQueuedRefsUndeliverableInClaudeCloud(ctx, cloud, &out)
	assert.Empty(t, out.String(), "an empty queue says nothing")

	const ref = "refs/entire/checkpoints/01/KVBJCWYA4YW6J5M9GP655HZN"
	require.NoError(t, checkpoint.NewPushQueue(filepath.Join(dir, ".git")).EnqueueEntry(
		checkpoint.PushQueueEntry{Ref: plumbing.ReferenceName(ref)}))

	warnQueuedRefsUndeliverableInClaudeCloud(ctx, pushSettings{}, &out)
	assert.Empty(t, out.String(), "outside the cloud the refs path drains the queue")

	warnQueuedRefsUndeliverableInClaudeCloud(ctx, cloud, &out)
	assert.Contains(t, out.String(), "1 checkpoint ref(s) stay queued")
	assert.Contains(t, out.String(), "refs/entire/*")
}
