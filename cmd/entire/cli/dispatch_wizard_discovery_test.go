package cli

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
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

func TestDiscoverRepoSlugLogsOnlyDiscoveryFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		remote  string
		wantLog bool
	}{
		{name: "unsupported origin", remote: "https://gitlab.com/acme/repo.git"},
		{name: "malformed origin", remote: "not a remote", wantLog: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repoRoot := t.TempDir()
			testutil.InitRepo(t, repoRoot)
			testutil.RunGit(t, repoRoot, "remote", "add", "origin", tc.remote)
			logRoot := t.TempDir()
			logger, err := logging.New(logging.Config{Root: entiredir.OpenerAt(logRoot), Dir: logging.LogsName, Level: slog.LevelDebug})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, logger.Close()) })
			require.Empty(t, discoverRepoSlug(logging.WithLogger(t.Context(), logger), repoRoot))
			require.NoError(t, logger.Close())
			content, err := os.ReadFile(filepath.Join(logRoot, logging.LogsDir, logging.LogFileName))
			if !tc.wantLog {
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			require.NoError(t, err)
			require.Contains(t, string(content), `"level":"DEBUG"`)
			require.Contains(t, string(content), "dispatch repository discovery skipped")
		})
	}
}
