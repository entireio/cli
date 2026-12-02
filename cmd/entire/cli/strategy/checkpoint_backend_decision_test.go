package strategy

import (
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
// no legacy branch, chdir'd into. Not parallel: t.Chdir and t.Setenv.
func newUndecidedBackendRepo(t *testing.T) string {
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
		name     string
		v1Ref    string
		wantType string
	}{
		{name: "no v1 branch: refs, recorded", wantType: "git-refs"},
		{name: "local v1 branch: legacy, recorded", v1Ref: "refs/heads/" + paths.MetadataBranchName, wantType: "git-branch"},
		{name: "remote-tracking v1 ref: legacy, recorded", v1Ref: "refs/remotes/origin/" + paths.MetadataBranchName, wantType: "git-branch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newUndecidedBackendRepo(t)
			if tc.v1Ref != "" {
				testutil.RunGit(t, root, "update-ref", tc.v1Ref, "HEAD")
			}
			EnsureCheckpointBackendDecided(t.Context())
			typ, source := backendSource(t)
			assert.Equal(t, tc.wantType, typ)
			assert.Equal(t, settings.CheckpointsSourceAuto, source)
		})
	}
}

// A recorded answer is never changed on its own: a v1 branch that appears
// later does not move a clone already decided for git-refs.
func TestEnsureCheckpointBackendDecided_RecordedAnswerSticks(t *testing.T) {
	root := newUndecidedBackendRepo(t)
	EnsureCheckpointBackendDecided(t.Context())
	testutil.RunGit(t, root, "branch", paths.MetadataBranchName)
	settings.ClearCheckpointBackendCache()
	EnsureCheckpointBackendDecided(t.Context())
	typ, source := backendSource(t)
	assert.Equal(t, "git-refs", typ)
	assert.Equal(t, settings.CheckpointsSourceAuto, source)
}

// A configured backend is never second-guessed.
func TestEnsureCheckpointBackendDecided_ConfiguredIsNotRecorded(t *testing.T) {
	root := newUndecidedBackendRepo(t)
	testutil.WriteFile(t, root, ".entire/settings.json", `{"enabled":true,"checkpoints":{"primary":{"type":"git-branch"}}}`)
	EnsureCheckpointBackendDecided(t.Context())
	cfg, source, err := settings.LoadCheckpointsConfigWithSource(t.Context())
	require.NoError(t, err)
	assert.Equal(t, settings.CheckpointsSourceProject, source)
	assert.Equal(t, "git-branch", cfg.Primary.Type)
}

// The real setup path (not EnsureCheckpointBackendDecided alone) records
// git-refs for a repository with no backend setting and creates no legacy
// branch, which a later decision would otherwise find and pick.
func TestEnsureSetupReport_RecordsRefsWithoutCreatingTheV1Branch(t *testing.T) {
	root := newUndecidedBackendRepo(t)
	_, err := EnsureSetupReport(t.Context(), true)
	require.NoError(t, err)
	typ, source := backendSource(t)
	assert.Equal(t, "git-refs", typ)
	assert.Equal(t, settings.CheckpointsSourceAuto, source)
	hasV1, err := settings.LocalV1BranchExists(t.Context(), root)
	require.NoError(t, err)
	assert.False(t, hasV1)
}

// A backend chosen by preferences.checkpoints is recorded, so a settings file
// without a checkpoints block that appears later keeps the clone on it.
func TestEnsureCheckpointBackendDecided_RecordsTheUserPreference(t *testing.T) {
	root := newUndecidedBackendRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName),
		[]byte(`{"global_enable":true,"preferences":{"checkpoints":{"primary":{"type":"git-refs"}}}}`), 0o600))
	testutil.RunGit(t, root, "branch", paths.MetadataBranchName)
	EnsureCheckpointBackendDecided(t.Context())

	testutil.WriteFile(t, root, ".entire/settings.local.json", `{}`)
	typ, source := backendSource(t)
	assert.Equal(t, "git-refs", typ)
	assert.Equal(t, settings.CheckpointsSourceAuto, source)
}

// A failed legacy-branch lookup records nothing: the write uses git-refs and
// the next one decides again.
func TestEnsureCheckpointBackendDecided_RefLookupFailureRecordsNothing(t *testing.T) {
	root := newUndecidedBackendRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "packed-refs"), []byte("garbage\n"), 0o644))
	EnsureCheckpointBackendDecided(t.Context())
	typ, source := backendSource(t)
	assert.Equal(t, "git-refs", typ)
	assert.Equal(t, settings.CheckpointsSourceAutoUnresolved, source)
	assert.Empty(t, settings.RecordedCheckpointBackend(t.Context(), root))
}
