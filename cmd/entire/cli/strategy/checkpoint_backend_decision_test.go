package strategy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// newUndecidedBackendRepo is a repository with an origin, no settings files and
// no legacy branch, chdir'd into, with the remote probe replaced by probe.
// Not parallel: t.Chdir, t.Setenv and the package-level probe.
func newUndecidedBackendRepo(t *testing.T, probe func(ctx context.Context, dir, target string) (bool, error)) string {
	t.Helper()
	root := t.TempDir()
	testutil.InitRepo(t, root)
	testutil.WriteFile(t, root, "f.txt", "x")
	testutil.GitAdd(t, root, "f.txt")
	testutil.GitCommit(t, root, "init")
	testutil.RunGit(t, root, "remote", "add", "origin", "https://example.invalid/acme/widgets.git")
	t.Chdir(root)
	paths.ClearWorktreeRootCache()
	t.Setenv(settings.EnvCheckpointsPrimary, "")
	configDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, configDir)
	require.NoError(t, os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{"global_enable":true}`), 0o600))
	t.Cleanup(settings.ClearOriginKeyCache)
	settings.ClearCheckpointBackendCache()
	t.Cleanup(settings.ClearCheckpointBackendCache)
	saved := checkpointBackendProbe
	checkpointBackendProbe = probe
	t.Cleanup(func() { checkpointBackendProbe = saved })
	return root
}

func backendSource(t *testing.T) (string, settings.CheckpointsSource) {
	t.Helper()
	settings.ClearCheckpointBackendCache() // read what is on disk, not the memo
	cfg, source, err := settings.LoadCheckpointsConfigWithSource(t.Context())
	require.NoError(t, err)
	require.NotNil(t, cfg)
	return cfg.Primary.Type, source
}

func TestEnsureCheckpointBackendDecided(t *testing.T) {
	cases := []struct {
		name       string
		probe      func(context.Context, string, string) (bool, error)
		wantType   string
		wantSource settings.CheckpointsSource
	}{
		{
			name:       "the remote has the v1 branch: legacy, recorded",
			probe:      func(context.Context, string, string) (bool, error) { return true, nil },
			wantType:   "git-branch",
			wantSource: settings.CheckpointsSourceAuto,
		},
		{
			name:       "the remote has no v1 branch: refs, recorded",
			probe:      func(context.Context, string, string) (bool, error) { return false, nil },
			wantType:   "git-refs",
			wantSource: settings.CheckpointsSourceAuto,
		},
		{
			name:       "the remote check fails: refs, not recorded",
			probe:      func(context.Context, string, string) (bool, error) { return false, errors.New("offline") },
			wantType:   "git-refs",
			wantSource: settings.CheckpointsSourceAutoUndecided,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newUndecidedBackendRepo(t, tc.probe)
			EnsureCheckpointBackendDecided(t.Context())
			typ, source := backendSource(t)
			assert.Equal(t, tc.wantType, typ)
			assert.Equal(t, tc.wantSource, source)
		})
	}
}

// A local v1 branch is a definite answer: recorded without asking the remote.
func TestEnsureCheckpointBackendDecided_LocalBranchSkipsTheRemote(t *testing.T) {
	root := newUndecidedBackendRepo(t, func(context.Context, string, string) (bool, error) {
		t.Fatal("the remote must not be asked when the clone has the v1 branch")
		return false, nil
	})
	testutil.RunGit(t, root, "branch", paths.MetadataBranchName)
	EnsureCheckpointBackendDecided(t.Context())
	typ, source := backendSource(t)
	assert.Equal(t, "git-branch", typ)
	assert.Equal(t, settings.CheckpointsSourceAuto, source)
}

// A recorded answer is reused: later hooks never ask the remote again.
func TestEnsureCheckpointBackendDecided_ReusesTheRecordedAnswer(t *testing.T) {
	calls := 0
	newUndecidedBackendRepo(t, func(context.Context, string, string) (bool, error) {
		calls++
		return false, nil
	})
	EnsureCheckpointBackendDecided(t.Context())
	settings.ClearCheckpointBackendCache()
	EnsureCheckpointBackendDecided(t.Context())
	assert.Equal(t, 1, calls)
}

// A failed check is retried by the next write.
func TestEnsureCheckpointBackendDecided_RetriesAfterAFailedCheck(t *testing.T) {
	calls := 0
	newUndecidedBackendRepo(t, func(context.Context, string, string) (bool, error) {
		calls++
		if calls == 1 {
			return false, errors.New("timeout")
		}
		return true, nil
	})
	EnsureCheckpointBackendDecided(t.Context())
	settings.ClearCheckpointBackendCache()
	EnsureCheckpointBackendDecided(t.Context())
	assert.Equal(t, 2, calls)
	typ, _ := backendSource(t)
	assert.Equal(t, "git-branch", typ)
}

// A configured backend is never second-guessed.
func TestEnsureCheckpointBackendDecided_ConfiguredSkipsTheRemote(t *testing.T) {
	root := newUndecidedBackendRepo(t, func(context.Context, string, string) (bool, error) {
		t.Fatal("a configured backend must not be checked")
		return false, nil
	})
	testutil.WriteFile(t, root, ".entire/settings.json", `{"enabled":true,"checkpoints":{"primary":{"type":"git-branch"}}}`)
	EnsureCheckpointBackendDecided(t.Context())
	cfg, source, err := settings.LoadCheckpointsConfigWithSource(t.Context())
	require.NoError(t, err)
	assert.Equal(t, settings.CheckpointsSourceProject, source)
	assert.Equal(t, "git-branch", cfg.Primary.Type)
}
