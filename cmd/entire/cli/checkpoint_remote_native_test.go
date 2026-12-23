package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCheckpointRemoteFlag_Entire(t *testing.T) {
	t.Parallel()
	provider, repo, err := parseCheckpointRemoteFlag("entire:acme/checkpoints.git")
	require.NoError(t, err)
	assert.Equal(t, checkpointProviderEntire, provider)
	assert.Equal(t, "acme/checkpoints", repo)
	for _, bad := range []string{"entire:acme", "entire:a/b/c", "entire:ab/checkpoints", "entire:acme/../x"} {
		_, _, err := parseCheckpointRemoteFlag(bad)
		require.Error(t, err, bad)
	}
}

// entireStoreTestRepo is a repository with origin and an optional checkpoints
// config, with the write-access probe swapped. Not parallel: t.Chdir and a
// package-level seam.
func entireStoreTestRepo(t *testing.T, origin, settingsJSON string) (dir string, probed *string) {
	t.Helper()
	dir = t.TempDir()
	testutil.InitRepo(t, dir)
	if origin != "" {
		testutil.RunGit(t, dir, "remote", "add", "origin", origin)
	}
	if settingsJSON != "" {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".entire"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".entire", "settings.json"), []byte(settingsJSON), 0o600))
	}
	t.Chdir(dir)
	var got string
	orig := nativeStoreDryRunPush
	t.Cleanup(func() { nativeStoreDryRunPush = orig })
	nativeStoreDryRunPush = func(_ context.Context, url string) error {
		got = url
		return errors.New("you do not have access to et/acme/checkpoints")
	}
	return dir, &got
}

const refsBackendSettings = `{"enabled":true,"checkpoints":{"primary":{"type":"git-refs"}}}`

// Not parallel: t.Chdir.
func TestCheckEntireCheckpointRemote_ProbesStoreOnOriginCluster(t *testing.T) {
	_, probed := entireStoreTestRepo(t, "entire://aws-us-east-2.entire.io/et/acme/app", refsBackendSettings)
	opts := EnableOptions{CheckpointRemote: "entire:ACME/checkpoints"}
	var out bytes.Buffer
	require.NoError(t, opts.checkEntireCheckpointRemote(context.Background(), &out, ""))
	assert.Equal(t, "entire://aws-us-east-2.entire.io/et/ACME/checkpoints", *probed)
	assert.Contains(t, out.String(), "couldn't confirm you can push to et/ACME/checkpoints")

	// Runs once per invocation.
	out.Reset()
	*probed = ""
	require.NoError(t, opts.checkEntireCheckpointRemote(context.Background(), &out, ""))
	assert.Empty(t, out.String())
	assert.Empty(t, *probed)
}

// Not parallel: t.Chdir.
func TestCheckEntireCheckpointRemote_RefusesNonNativeOrigin(t *testing.T) {
	for _, origin := range []string{"", "https://github.com/acme/app.git", "entire://aws-us-east-2.entire.io/gh/acme/app"} {
		t.Run(origin, func(t *testing.T) {
			_, probed := entireStoreTestRepo(t, origin, refsBackendSettings)
			opts := EnableOptions{CheckpointRemote: "entire:acme/checkpoints"}
			err := opts.checkEntireCheckpointRemote(context.Background(), io.Discard, "")
			require.ErrorIs(t, err, remote.ErrEntireStoreNeedsNativeOrigin)
			assert.Contains(t, err.Error(), "use a github: or gitlab: checkpoint repository instead")
			assert.Empty(t, *probed)
		})
	}
}

// Not parallel: t.Chdir.
func TestCheckEntireCheckpointRemote_RefusesBranchBackend(t *testing.T) {
	const origin = "entire://aws-us-east-2.entire.io/et/acme/app"
	for _, tc := range []struct{ name, settings, backend string }{
		{"default backend", `{"enabled":true}`, ""},
		{"explicit branch", refsBackendSettings, checkpointBackendBranchAlias},
		{"configured branch", `{"enabled":true,"checkpoints":{"primary":{"type":"git-branch"}}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, probed := entireStoreTestRepo(t, origin, tc.settings)
			opts := EnableOptions{CheckpointRemote: "entire:acme/checkpoints"}
			err := opts.checkEntireCheckpointRemote(context.Background(), io.Discard, tc.backend)
			require.ErrorContains(t, err, "not on the entire/checkpoints/v1 branch")
			assert.Empty(t, *probed)
		})
	}
	_, _ = entireStoreTestRepo(t, origin, `{"enabled":true}`)
	opts := EnableOptions{CheckpointRemote: "entire:acme/checkpoints"}
	require.NoError(t, opts.checkEntireCheckpointRemote(context.Background(), io.Discard, checkpointBackendRefsAlias), "passing --checkpoint-backend refs with the store is enough")
}

// Not parallel: t.Chdir.
func TestCheckEntireCheckpointRemote_OtherProjectWarnsWithoutProbe(t *testing.T) {
	_, probed := entireStoreTestRepo(t, "entire://aws-us-east-2.entire.io/et/other/app", refsBackendSettings)
	opts := EnableOptions{CheckpointRemote: "entire:acme/checkpoints"}
	var out bytes.Buffer
	require.NoError(t, opts.checkEntireCheckpointRemote(context.Background(), &out, ""))
	assert.Contains(t, out.String(), "checkpoints in et/acme/checkpoints won't appear on entire.io")
	assert.Contains(t, out.String(), "project (other)")
	assert.Empty(t, *probed)
}

// Not parallel: t.Chdir.
func TestCheckpointRemoteSwitchAndLocalNotes(t *testing.T) {
	_, _ = entireStoreTestRepo(t, "entire://aws-us-east-2.entire.io/et/proj/app",
		`{"enabled":true,"checkpoints":{"primary":{"type":"git-refs"}},"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"proj/old-checkpoints"}}}`)

	var out bytes.Buffer
	opts := EnableOptions{CheckpointRemote: "entire:proj/checkpoints"}
	require.NoError(t, opts.checkEntireCheckpointRemote(context.Background(), &out, ""))
	assert.Contains(t, out.String(), "checkpoints already saved to github:proj/old-checkpoints stay there, and entire.io will stop showing them")

	out.Reset()
	warnCheckpointRemoteSwitch(context.Background(), &out, "github:PROJ/old-checkpoints")
	assert.Empty(t, out.String(), "re-setting the same store is not a switch")

	out.Reset()
	noteEntireStoreSavedLocally(&out, "entire:proj/checkpoints", settings.EntireSettingsLocalFile)
	assert.Contains(t, out.String(), "entire.io reads checkpoint_remote only from .entire/settings.json")
	out.Reset()
	noteEntireStoreSavedLocally(&out, "entire:proj/checkpoints", settings.EntireSettingsFile)
	noteEntireStoreSavedLocally(&out, "github:proj/checkpoints", settings.EntireSettingsLocalFile)
	assert.Empty(t, out.String())
}

// Not parallel: t.Chdir.
func TestUpdateStrategyOptions_RefusedEntireStoreSavesNothing(t *testing.T) {
	dir, _ := entireStoreTestRepo(t, "https://github.com/acme/app.git", refsBackendSettings)
	err := updateStrategyOptions(context.Background(), io.Discard, EnableOptions{CheckpointRemote: "entire:acme/checkpoints", errOut: io.Discard})
	require.ErrorIs(t, err, remote.ErrEntireStoreNeedsNativeOrigin)
	data, err := os.ReadFile(filepath.Join(dir, ".entire", "settings.json"))
	require.NoError(t, err)
	assert.JSONEq(t, refsBackendSettings, string(data))
}

// An Entire checkpoint repository takes only refs/entire/checkpoints/* refs:
// switching a clone that pushes to one onto the v1 branch is refused and
// leaves settings unchanged, while other stores still switch.
//
// Not parallel: t.Chdir.
func TestUpdateCheckpointBackend_EntireStoreRefusesGitBranch(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, provider, repo string
		refused              bool
	}{
		{"entire", "entire", "proj/checkpoints", true},
		// A malformed repo is still an Entire store; it must not slip past.
		{"entire malformed repo", "Entire", "proj/a/b", true},
		{"github", "github", "proj/checkpoints", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _ = entireStoreTestRepo(t, "", `{"enabled":true,"checkpoints":{"primary":{"type":"git-refs"}},"strategy_options":{"checkpoint_remote":{"provider":"`+tc.provider+`","repo":"`+tc.repo+`"}}}`)
			err := updateCheckpointBackend(ctx, io.Discard, EnableOptions{CheckpointBackend: checkpointBackendBranchAlias})
			cfg, cfgErr := settings.LoadCheckpointsConfig(ctx)
			require.NoError(t, cfgErr)
			if tc.refused {
				require.ErrorContains(t, err, "entire/checkpoints/v1")
				assert.True(t, checkpoint.PrimaryIsRefs(cfg), "a refused switch leaves the backend unchanged")
				return
			}
			require.NoError(t, err)
			assert.False(t, checkpoint.PrimaryIsRefs(cfg))
		})
	}
}

// Not parallel: t.Chdir.
func TestDryRunPushToStore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	bare := filepath.Join(t.TempDir(), "store.git")
	testutil.RunGit(t, dir, "init", "--bare", bare)

	require.NoError(t, dryRunPushToStore(ctx, bare), "a repository without HEAD has nothing to probe with")

	testutil.WriteFile(t, dir, "f.txt", "x")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	require.NoError(t, dryRunPushToStore(ctx, bare), "a writable store")
	out := testutil.RunGit(t, bare, "for-each-ref")
	assert.Empty(t, strings.TrimSpace(out), "a dry run writes nothing")

	err := dryRunPushToStore(ctx, filepath.Join(t.TempDir(), "missing.git"))
	require.Error(t, err)
}

// Not parallel: t.Chdir.
func TestEntireStoreBackendError_SanitizesRepo(t *testing.T) {
	_, _ = entireStoreTestRepo(t, "", `{"enabled":true}`)
	err := entireStoreBackendError(context.Background(), "proj/\x1b]0;pwned\x07x", checkpoint.BackendTypeGitBranch)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "\x1b")
	assert.NotContains(t, err.Error(), "\x07")
}

// enable --checkpoint-backend git-branch without repeating --checkpoint-remote
// is refused while an Entire store is configured; other stores, git-refs and
// no backend change pass.
//
// Not parallel: t.Chdir.
func TestCheckEntireCheckpointRemote_BackendChangeChecksConfiguredStore(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, provider, backend string
		refused                 bool
	}{
		{"entire git-branch", "entire", checkpoint.BackendTypeGitBranch, true},
		{"entire branch alias", "entire", checkpointBackendBranchAlias, true},
		{"entire git-refs", "entire", checkpoint.BackendTypeGitRefs, false},
		{"entire unchanged", "entire", "", false},
		{"github git-branch", "github", checkpoint.BackendTypeGitBranch, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _ = entireStoreTestRepo(t, "", `{"enabled":true,"checkpoints":{"primary":{"type":"git-refs"}},"strategy_options":{"checkpoint_remote":{"provider":"`+tc.provider+`","repo":"proj/checkpoints"}}}`)
			opts := EnableOptions{CheckpointBackend: tc.backend}
			err := opts.checkEntireCheckpointRemote(ctx, io.Discard, tc.backend)
			if tc.refused {
				require.ErrorContains(t, err, "entire/checkpoints/v1")
				return
			}
			require.NoError(t, err)
		})
	}
}

// The switch from git-branch to git-refs is refused while v1 checkpoints have
// no ref: an Entire store never receives v1, migrate-checkpoints converts them
// only before the switch, and the switch back is refused. Covers configure
// --checkpoint-backend with a configured store and --checkpoint-backend with
// --checkpoint-remote together.
//
// Not parallel: t.Chdir.
func TestEntireStore_SwitchToGitRefsRefusedWhileV1Unconverted(t *testing.T) {
	ctx := context.Background()
	const branchStore = `{"enabled":true,"checkpoints":{"primary":{"type":"git-branch"}},"strategy_options":{"checkpoint_remote":{"provider":"entire","repo":"proj/checkpoints"}}}`
	// Writes one checkpoint to entire/checkpoints/v1 of the repository
	// entireStoreTestRepo moved into.
	writeV1 := func(t *testing.T) {
		t.Helper()
		repo, err := strategy.OpenRepository(context.Background())
		require.NoError(t, err)
		defer repo.Close()
		writeCommittedResumeCheckpoint(t, repo, id.MustCheckpointID("aa11bb22cc33"), "session-v1", time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))
	}

	t.Run("configured store, unconverted", func(t *testing.T) {
		_, _ = entireStoreTestRepo(t, "", branchStore)
		writeV1(t)
		err := updateCheckpointBackend(ctx, io.Discard, EnableOptions{CheckpointBackend: checkpointBackendRefsAlias})
		require.ErrorContains(t, err, "1 checkpoint(s) on the entire/checkpoints/v1 branch")
		require.ErrorContains(t, err, "entire doctor migrate-checkpoints")
		cfg, cfgErr := settings.LoadCheckpointsConfig(ctx)
		require.NoError(t, cfgErr)
		assert.False(t, checkpoint.PrimaryIsRefs(cfg), "a refused switch leaves the backend unchanged")
	})

	t.Run("configured store, migrated", func(t *testing.T) {
		_, _ = entireStoreTestRepo(t, "", branchStore)
		writeV1(t)
		require.NoError(t, runMigrateCheckpoints(ctx, io.Discard, false, ""))
		require.NoError(t, updateCheckpointBackend(ctx, io.Discard, EnableOptions{CheckpointBackend: checkpoint.BackendTypeGitRefs}))
		cfg, cfgErr := settings.LoadCheckpointsConfig(ctx)
		require.NoError(t, cfgErr)
		assert.True(t, checkpoint.PrimaryIsRefs(cfg))
	})

	t.Run("configured store, nothing on v1", func(t *testing.T) {
		_, _ = entireStoreTestRepo(t, "", branchStore)
		require.NoError(t, updateCheckpointBackend(ctx, io.Discard, EnableOptions{CheckpointBackend: checkpoint.BackendTypeGitRefs}))
	})

	t.Run("new store with the backend in one run", func(t *testing.T) {
		_, _ = entireStoreTestRepo(t, "entire://aws-us-east-2.entire.io/et/acme/app", `{"enabled":true,"checkpoints":{"primary":{"type":"git-branch"}}}`)
		writeV1(t)
		opts := EnableOptions{CheckpointRemote: "entire:acme/checkpoints", CheckpointBackend: checkpoint.BackendTypeGitRefs}
		err := opts.checkEntireCheckpointRemote(ctx, io.Discard, checkpoint.BackendTypeGitRefs)
		require.ErrorContains(t, err, "entire doctor migrate-checkpoints")
	})

	t.Run("other stores keep switching freely", func(t *testing.T) {
		_, _ = entireStoreTestRepo(t, "", `{"enabled":true,"checkpoints":{"primary":{"type":"git-branch"}},"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"proj/checkpoints"}}}`)
		writeV1(t)
		require.NoError(t, updateCheckpointBackend(ctx, io.Discard, EnableOptions{CheckpointBackend: checkpoint.BackendTypeGitRefs}))
	})

	t.Run("count failure refuses", func(t *testing.T) {
		_, _ = entireStoreTestRepo(t, "", branchStore)
		orig := countUnconvertedV1Checkpoints
		t.Cleanup(func() { countUnconvertedV1Checkpoints = orig })
		countUnconvertedV1Checkpoints = func(context.Context) (int, error) { return 0, errors.New("boom") }
		require.ErrorContains(t, updateCheckpointBackend(ctx, io.Discard, EnableOptions{CheckpointBackend: checkpoint.BackendTypeGitRefs}), "boom")
	})
}

// Diverged checkpoints do not block the switch: migrate-checkpoints still
// resolves them after it, so only the ones a migration would convert count.
func TestUnconvertedV1Count_LeavesOutDiverged(t *testing.T) {
	t.Parallel()
	cid := id.MustCheckpointID("aa11bb22cc33")
	assert.Equal(t, 0, unconvertedV1Count(checkpoint.MigrateResult{Diverged: []checkpoint.DivergedLegacyCheckpoint{{ID: cid}}}))
	assert.Equal(t, 1, unconvertedV1Count(checkpoint.MigrateResult{Migrated: []id.CheckpointID{cid}, Diverged: []checkpoint.DivergedLegacyCheckpoint{{ID: cid}}}))
}

// On the git-branch backend an Entire store receives nothing, so status and
// enable must say checkpoints stay local, not name the store as the sync
// destination.
//
// Not parallel: t.Chdir.
func TestStatusAndEnable_EntireStoreOnGitBranchIsNotSyncing(t *testing.T) {
	_, _ = entireStoreTestRepo(t, "entire://aws-us-east-2.entire.io/et/acme/app",
		`{"enabled":true,"checkpoints":{"primary":{"type":"git-branch"}},"strategy_options":{"checkpoint_remote":{"provider":"entire","repo":"acme/checkpoints"}}}`)

	var statusOut bytes.Buffer
	require.NoError(t, runStatus(t.Context(), &statusOut, false, false))
	assert.Contains(t, statusOut.String(), "Checkpoints NOT syncing")
	assert.Contains(t, statusOut.String(), "takes only the git-refs checkpoint backend")
	assert.NotContains(t, statusOut.String(), "dedicated checkpoint remote")

	cmd := newEnableCmd()
	var enableOut bytes.Buffer
	cmd.SetOut(&enableOut)
	cmd.SetErr(&enableOut)
	cmd.SetArgs(nil)
	require.NoError(t, cmd.Execute())
	assert.Contains(t, enableOut.String(), "Checkpoints will not be uploaded and stay in this clone")
	assert.Contains(t, enableOut.String(), "entire doctor migrate-checkpoints")
	assert.NotContains(t, enableOut.String(), "dedicated destination")
}
