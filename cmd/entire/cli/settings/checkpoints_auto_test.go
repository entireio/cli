package settings

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// newCheckpointBackendRepo is a committed repository with no settings files,
// an isolated user config dir and no backend env override.
//
// t.Setenv makes these tests process-global, so none of them call t.Parallel.
func newCheckpointBackendRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	testutil.InitRepo(t, root)
	testutil.WriteFile(t, root, "f.txt", "x")
	testutil.GitAdd(t, root, "f.txt")
	testutil.GitCommit(t, root, "init")
	t.Setenv(EnvCheckpointsPrimary, "")
	t.Setenv(EnvCheckpointsMirrors, "")
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	writeUserSettingsFile(t, `{"global_enable":true}`)
	ClearCheckpointBackendCache()
	t.Cleanup(ClearCheckpointBackendCache)
	t.Cleanup(ClearOriginKeyCache)
	return root
}

func writeRepoSettings(t *testing.T, root, file, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte(content), 0o644))
}

func writeUserSettingsFile(t *testing.T, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName), []byte(content), 0o600))
}

const (
	v1Settings     = `{"enabled":true,"checkpoints":{"primary":{"type":"git-branch"}}}`
	refsSettings   = `{"enabled":true,"checkpoints":{"primary":{"type":"git-refs"}}}`
	userRefsPref   = `{"global_enable":true,"preferences":{"checkpoints":{"primary":{"type":"git-refs"}}}}`
	userBranchPref = `{"global_enable":true,"preferences":{"checkpoints":{"primary":{"type":"git-branch"}}}}`
)

func TestLoadCheckpointsConfig_Precedence(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(t *testing.T, root string)
		wantType   string // "" means no config (legacy default)
		wantSource CheckpointsSource
	}{
		{
			name: "env beats a project file",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, v1Settings)
				t.Setenv(EnvCheckpointsPrimary, "git-refs")
			},
			wantType: "git-refs", wantSource: CheckpointsSourceEnv,
		},
		{
			name: "local file beats the project file",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, v1Settings)
				writeRepoSettings(t, root, EntireSettingsLocalFile, refsSettings)
			},
			wantType: "git-refs", wantSource: CheckpointsSourceLocal,
		},
		{
			name: "a project file pinning the v1 branch keeps it under a user refs preference",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, v1Settings)
				writeUserSettingsFile(t, `{"global_enable":true,"preferences":{"checkpoints":{"primary":{"type":"git-refs"}}}}`)
			},
			wantType: "git-branch", wantSource: CheckpointsSourceProject,
		},
		{
			name: "user preference beats the auto decision",
			setup: func(t *testing.T, root string) {
				testutil.RunGit(t, root, "branch", paths.MetadataBranchName)
				writeUserSettingsFile(t, userRefsPref)
			},
			wantType: "git-refs", wantSource: CheckpointsSourceUser,
		},
		{
			name: "a settings file without a checkpoints block ignores the user preference",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, `{"enabled":true}`)
				writeUserSettingsFile(t, userBranchPref)
			},
			wantType: "git-refs", wantSource: CheckpointsSourceAutoUndecided,
		},
		{
			name: "user preference applies with no settings file",
			setup: func(t *testing.T, _ string) {
				writeUserSettingsFile(t, userBranchPref)
			},
			wantType: "git-branch", wantSource: CheckpointsSourceUser,
		},
		{
			name: "a recorded refs decision survives a later settings.local.json without checkpoints",
			setup: func(t *testing.T, root string) {
				require.NoError(t, RecordCheckpointBackendDecision(t.Context(), root, false))
				ClearCheckpointBackendCache()
				writeRepoSettings(t, root, EntireSettingsLocalFile, `{}`)
			},
			wantType: "git-refs", wantSource: CheckpointsSourceAuto,
		},
		{
			name: "a settings file without a checkpoints block and no v1 branch is refs",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, `{"enabled":true}`)
			},
			wantType: "git-refs", wantSource: CheckpointsSourceAutoUndecided,
		},
		{
			name: "a settings file without a checkpoints block keeps a local v1 branch",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, `{"enabled":true}`)
				testutil.RunGit(t, root, "branch", paths.MetadataBranchName)
			},
			wantType: "git-branch", wantSource: CheckpointsSourceAutoV1Branch,
		},
		{
			name: "a settings file without a checkpoints block keeps a remote-tracking v1 ref",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsLocalFile, `{}`)
				testutil.RunGit(t, root, "update-ref", "refs/remotes/origin/"+paths.MetadataBranchName, "HEAD")
			},
			wantType: "git-branch", wantSource: CheckpointsSourceAutoV1Branch,
		},
		{
			name: "no settings files and no user-tier setup keeps the legacy default",
			setup: func(t *testing.T, _ string) {
				writeUserSettingsFile(t, `{}`)
			},
			wantType: "", wantSource: CheckpointsSourceDefault,
		},
		{
			name:     "auto: no legacy branch anywhere local is refs, undecided",
			setup:    func(*testing.T, string) {},
			wantType: "git-refs", wantSource: CheckpointsSourceAutoUndecided,
		},
		{
			name: "auto: a local v1 branch keeps the legacy backend",
			setup: func(t *testing.T, root string) {
				testutil.RunGit(t, root, "branch", paths.MetadataBranchName)
			},
			wantType: "git-branch", wantSource: CheckpointsSourceAutoV1Branch,
		},
		{
			name: "auto: a remote-tracking v1 ref keeps the legacy backend",
			setup: func(t *testing.T, root string) {
				testutil.RunGit(t, root, "update-ref", "refs/remotes/origin/"+paths.MetadataBranchName, "HEAD")
			},
			wantType: "git-branch", wantSource: CheckpointsSourceAutoV1Branch,
		},
		{
			name: "auto: a recorded decision is reused over the local refs",
			setup: func(t *testing.T, root string) {
				testutil.RunGit(t, root, "branch", paths.MetadataBranchName)
				require.NoError(t, RecordCheckpointBackendDecision(t.Context(), root, false))
				ClearCheckpointBackendCache()
			},
			wantType: "git-refs", wantSource: CheckpointsSourceAuto,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newCheckpointBackendRepo(t)
			tc.setup(t, root)
			cfg, source, err := LoadCheckpointsConfigWithSource(WithWorktreeRoot(t.Context(), root))
			require.NoError(t, err)
			assert.Equal(t, tc.wantSource, source)
			if tc.wantType == "" {
				assert.Nil(t, cfg)
				return
			}
			require.NotNil(t, cfg)
			assert.Equal(t, tc.wantType, cfg.Primary.Type)
		})
	}
}

// The decision is shared by every worktree of the clone.
func TestRecordCheckpointBackendDecision_SharedAcrossWorktrees(t *testing.T) {
	root := newCheckpointBackendRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	testutil.RunGit(t, root, "worktree", "add", "-b", "linked", linked)
	require.NoError(t, RecordCheckpointBackendDecision(t.Context(), root, true))
	ClearCheckpointBackendCache()

	cfg, source, err := LoadCheckpointsConfigWithSource(WithWorktreeRoot(t.Context(), linked))
	require.NoError(t, err)
	assert.Equal(t, CheckpointsSourceAuto, source)
	assert.Equal(t, "git-branch", cfg.Primary.Type)
}

// checkpoints is a machine-wide preference; a repos entry carrying it is
// dropped with a reason, and the rest of the entry still applies.
func TestUserTier_ReposCheckpointsIsRejected(t *testing.T) {
	root, project, local := newUserTierRepo(t)
	testutil.InitRepo(t, root)
	writeUserSettings(t, `{"repos":{`+jsonString(root)+`:{"review_fix_agent":"codex","checkpoints":{"primary":{"type":"git-refs"}}}}}`)

	s, err := loadMergedSettings(t.Context(), project, "", local)
	require.NoError(t, err)
	assert.Equal(t, "codex", s.ReviewFixAgent)
	require.Len(t, s.UserLayerRejections(), 1)
	assert.Contains(t, s.UserLayerRejections()[0], "checkpoints")
}

func TestEnableGlobalWithCheckpointBackend_KeepsOtherPreferences(t *testing.T) {
	newCheckpointBackendRepo(t)
	writeUserSettingsFile(t, `{"preferences":{"log_level":"debug"}}`)

	path, err := EnableGlobalWithCheckpointBackend(t.Context(), "git-refs")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName), path)
	assert.Equal(t, "git-refs", UserCheckpointBackend(t.Context()))
	data, err := os.ReadFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"log_level": "debug"`)
	assert.Contains(t, string(data), `"global_enable": true`)
}

// A preferences block the backend cannot be written into refuses the whole
// write: global enable is not turned on without the requested backend.
func TestEnableGlobalWithCheckpointBackend_FailureWritesNothing(t *testing.T) {
	newCheckpointBackendRepo(t)
	const original = `{"preferences":[]}`
	writeUserSettingsFile(t, original)

	_, err := EnableGlobalWithCheckpointBackend(t.Context(), "git-refs")
	require.Error(t, err)
	data, readErr := os.ReadFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName))
	require.NoError(t, readErr)
	assert.JSONEq(t, original, string(data))
}

// A preferences block holding a setting Entire rejects is dropped whole when
// read, so a backend written into it would be ignored: the write is refused
// and global enable stays off.
func TestEnableGlobalWithCheckpointBackend_RefusesABlockReadingWouldDrop(t *testing.T) {
	newCheckpointBackendRepo(t)
	const original = `{"preferences":{"summary_timeout_seconds":-1}}`
	writeUserSettingsFile(t, original)

	_, err := EnableGlobalWithCheckpointBackend(t.Context(), "git-refs")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "preferences")
	data, readErr := os.ReadFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName))
	require.NoError(t, readErr)
	assert.JSONEq(t, original, string(data))
}

// The first automatic decision wins: a later claim with a different answer
// adopts it instead of replacing it.
func TestClaimCheckpointBackendDecision_FirstWins(t *testing.T) {
	root := newCheckpointBackendRepo(t)
	got, err := ClaimCheckpointBackendDecision(t.Context(), root, false)
	require.NoError(t, err)
	assert.Equal(t, "git-refs", got)
	ClearCheckpointBackendCache()

	got, err = ClaimCheckpointBackendDecision(t.Context(), root, true)
	require.NoError(t, err)
	assert.Equal(t, "git-refs", got)
	ClearCheckpointBackendCache()
	assert.Equal(t, "git-refs", RecordedCheckpointBackend(t.Context(), root))
}

// Concurrent first-use claims with different answers all adopt one winner.
func TestClaimCheckpointBackendDecision_ConcurrentCallersAgree(t *testing.T) {
	root := newCheckpointBackendRepo(t)
	const callers = 8
	results := make([]string, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() {
			results[i], errs[i] = ClaimCheckpointBackendDecision(t.Context(), root, i%2 == 0)
		})
	}
	wg.Wait()
	for i := range callers {
		require.NoError(t, errs[i])
		assert.Equal(t, results[0], results[i])
	}
	ClearCheckpointBackendCache()
	assert.Equal(t, results[0], RecordedCheckpointBackend(t.Context(), root))
}

// A failed legacy-branch lookup must not fall back to the legacy branch (which
// would create entire/checkpoints/v1) and must not be recorded or cached, so
// the next call decides again.
func TestLoadCheckpointsConfig_RefLookupFailureUsesRefsUndecided(t *testing.T) {
	root := newCheckpointBackendRepo(t)
	packed := filepath.Join(root, ".git", "packed-refs")
	require.NoError(t, os.WriteFile(packed, []byte("garbage\n"), 0o644))

	cfg, source, err := LoadCheckpointsConfigWithSource(WithWorktreeRoot(t.Context(), root))
	require.NoError(t, err)
	assert.Equal(t, CheckpointsSourceAutoUnresolved, source)
	require.NotNil(t, cfg)
	assert.Equal(t, "git-refs", cfg.Primary.Type)
	assert.Empty(t, RecordedCheckpointBackend(t.Context(), root))

	require.NoError(t, os.Remove(packed))
	_, source, err = LoadCheckpointsConfigWithSource(WithWorktreeRoot(t.Context(), root))
	require.NoError(t, err)
	assert.Equal(t, CheckpointsSourceAutoUndecided, source)
}

// The recorded decision is read once per process: a checkpoint ID mint must
// not re-read the decision file.
func TestRecordedCheckpointBackend_Memoized(t *testing.T) {
	root := newCheckpointBackendRepo(t)
	require.NoError(t, RecordCheckpointBackendDecision(t.Context(), root, false))
	ClearCheckpointBackendCache()
	assert.Equal(t, "git-refs", RecordedCheckpointBackend(t.Context(), root))

	require.NoError(t, os.Remove(filepath.Join(root, ".git", checkpointBackendDecisionFile)))
	assert.Equal(t, "git-refs", RecordedCheckpointBackend(t.Context(), root))
}
