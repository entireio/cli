package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/stretchr/testify/require"
)

func TestDiscoverLocalRepoSlugsReportsExpiredBudget(t *testing.T) {
	t.Parallel()
	currentRepo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.Mkdir(currentRepo, 0o755))
	logRoot := t.TempDir()
	logger, err := logging.New(logging.Config{Root: entiredir.OpenerAt(logRoot), Dir: logging.LogsName})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, logger.Close()) })
	// An earlier parent deadline injects an exhausted budget without sleeping
	// or changing the process-wide discovery timeout.
	ctx, cancel := context.WithDeadline(logging.WithLogger(t.Context(), logger), time.Now().Add(-time.Second))
	defer cancel()
	require.Empty(t, discoverLocalRepoSlugs(ctx, currentRepo))
	require.NoError(t, logger.Close())
	content, err := os.ReadFile(filepath.Join(logRoot, logging.LogsDir, logging.LogFileName))
	require.NoError(t, err)
	require.Contains(t, string(content), "dispatch repository discovery truncated")
	require.Contains(t, string(content), context.DeadlineExceeded.Error())
}
