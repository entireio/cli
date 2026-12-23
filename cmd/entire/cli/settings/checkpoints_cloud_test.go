package settings

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/cloudsession"
)

// Claude Code's cloud GitHub proxy rejects pushes to refs/entire/*, so a
// repository whose settings pin git-refs writes to the v1 branch in a cloud
// session. These tests set process env and do not run in parallel.
func TestLoadCheckpointsConfig_ClaudeCloud(t *testing.T) {
	cases := []struct {
		name        string
		setup       func(t *testing.T, root string)
		wantType    string // "" means no config (legacy default)
		wantSource  CheckpointsSource
		wantMirrors []string
	}{
		{
			name: "a project git-refs block moves to the v1 branch",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, refsSettings)
			},
			wantType: "git-branch", wantSource: CheckpointsSourceClaudeCloud,
		},
		{
			name: "a local git-refs block moves to the v1 branch",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, v1Settings)
				writeRepoSettings(t, root, EntireSettingsLocalFile, refsSettings)
			},
			wantType: "git-branch", wantSource: CheckpointsSourceClaudeCloud,
		},
		{
			name: "the git-refs config block is dropped and a git-branch mirror is folded into the primary",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, `{"enabled":true,"checkpoints":{"primary":{"type":"git-refs","config":{"x":1}},"mirrors":[{"type":"git-branch"},{"type":"fs"}]}}`)
			},
			wantType: "git-branch", wantSource: CheckpointsSourceClaudeCloud, wantMirrors: []string{"fs"},
		},
		{
			name: "an explicit env primary wins",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, refsSettings)
				t.Setenv(EnvCheckpointsPrimary, "git-refs")
			},
			wantType: "git-refs", wantSource: CheckpointsSourceEnv,
		},
		{
			name: "a project git-branch block is unchanged",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, v1Settings)
			},
			wantType: "git-branch", wantSource: CheckpointsSourceProject,
		},
		{
			name: "a settings file without a block keeps the legacy default",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, `{"enabled":true}`)
			},
			wantType: "", wantSource: CheckpointsSourceDefault,
		},
		{
			name: "a user preference is unchanged",
			setup: func(t *testing.T, _ string) {
				writeUserSettingsFile(t, userRefsPref)
			},
			wantType: "git-refs", wantSource: CheckpointsSourceUser,
		},
		{
			name:     "an undecided clone stays on git-refs",
			setup:    func(*testing.T, string) {},
			wantType: "git-refs", wantSource: CheckpointsSourceAutoUndecided,
		},
		{
			name: "a recorded decision is unchanged",
			setup: func(t *testing.T, root string) {
				require.NoError(t, RecordCheckpointBackendDecision(t.Context(), root, false))
				ClearCheckpointBackendCache()
			},
			wantType: "git-refs", wantSource: CheckpointsSourceAuto,
		},
		{
			name: "a clone holding checkpoints for manual upload stays on git-refs",
			setup: func(t *testing.T, root string) {
				writeRepoSettings(t, root, EntireSettingsFile, refsSettings)
				saveManualPushPolicy(t, root)
			},
			wantType: "git-refs", wantSource: CheckpointsSourceProject,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newCheckpointBackendRepo(t)
			t.Setenv(cloudsession.EnvRemote, "true")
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
			if tc.wantSource == CheckpointsSourceClaudeCloud {
				assert.Empty(t, cfg.Primary.Config, "the git-refs config block does not apply to git-branch")
			}
			var mirrors []string
			for _, m := range cfg.Mirrors {
				mirrors = append(mirrors, m.Type)
			}
			assert.Equal(t, tc.wantMirrors, mirrors)
		})
	}
}

func TestLoadCheckpointsConfig_ClaudeCloudOffKeepsRefs(t *testing.T) {
	root := newCheckpointBackendRepo(t)
	writeRepoSettings(t, root, EntireSettingsFile, refsSettings)
	cfg, source, err := LoadCheckpointsConfigWithSource(WithWorktreeRoot(t.Context(), root))
	require.NoError(t, err)
	assert.Equal(t, CheckpointsSourceProject, source)
	require.NotNil(t, cfg)
	assert.Equal(t, "git-refs", cfg.Primary.Type)
}

// The cloud backend is never written down: a clone that later runs outside
// the cloud is on the backend its settings name.
func TestEnsureCheckpointBackendDecided_ClaudeCloudRecordsNothing(t *testing.T) {
	root := newCheckpointBackendRepo(t)
	writeRepoSettings(t, root, EntireSettingsFile, refsSettings)
	t.Setenv(cloudsession.EnvRemote, "true")
	t.Chdir(root)

	EnsureCheckpointBackendDecided(WithWorktreeRoot(t.Context(), root))

	ClearCheckpointBackendCache()
	assert.Empty(t, RecordedCheckpointBackend(t.Context(), root))
}

func saveManualPushPolicy(t *testing.T, root string) {
	t.Helper()
	commonDir, err := cachedCommonDir(t.Context(), root)
	require.NoError(t, err)
	require.NoError(t, saveCheckpointPushPolicyAt(commonDir, CheckpointPushPolicyManual))
}
