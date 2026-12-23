package strategy

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/vercelconfig"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		val  string
		want bool
	}{
		{"remote name", "origin", false},
		{"SSH SCP", "git@github.com:org/repo.git", true},
		{"HTTPS", "https://github.com/org/repo.git", true},
		{"SSH protocol", "ssh://git@github.com/org/repo.git", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, remote.IsURL(tt.val))
		})
	}
}

// Not parallel: uses t.Chdir()
func TestFetchBranchIfMissing_CreatesLocalFromRemote(t *testing.T) {
	ctx := context.Background()

	// Set up a "remote" repo with a branch
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")

	// Get the default branch name before switching
	defaultBranch := strings.TrimSpace(testutil.RunGit(t, remoteDir, "rev-parse", "--abbrev-ref", "HEAD"))

	// Create an orphan branch in the remote repo (simulating entire/checkpoints/v1)
	testutil.RunGit(t, remoteDir, "checkout", "--orphan", "entire/checkpoints/v1")

	testutil.RunGit(t, remoteDir, "rm", "-rf", ".")

	testutil.WriteFile(t, remoteDir, "metadata.json", `{"test": true}`)
	testutil.GitAdd(t, remoteDir, "metadata.json")

	testutil.RunGit(t, remoteDir, "-c", "commit.gpgsign=false", "commit", "-m", "checkpoint data")

	// Go back to the default branch
	testutil.RunGit(t, remoteDir, "checkout", defaultBranch)

	// Set up local repo
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	t.Chdir(localDir)

	// Verify branch doesn't exist locally
	assert.False(t, testutil.BranchExists(t, localDir, "entire/checkpoints/v1"))

	// Fetch using the remote dir as a URL (local path)
	require.NoError(t, fetchMetadataBranchIfMissing(ctx, remoteDir))

	// Verify the branch now exists locally
	assert.True(t, testutil.BranchExists(t, localDir, "entire/checkpoints/v1"))
}

// Not parallel: uses t.Chdir()
func TestFetchBranchIfMissing_NoOpWhenBranchExistsLocally(t *testing.T) {
	ctx := context.Background()

	// Set up local repo with the branch already existing
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	// Get the default branch name before switching
	defaultBranch := strings.TrimSpace(testutil.RunGit(t, localDir, "rev-parse", "--abbrev-ref", "HEAD"))

	// Create the branch locally
	testutil.RunGit(t, localDir, "checkout", "--orphan", "entire/checkpoints/v1")

	testutil.RunGit(t, localDir, "rm", "-rf", ".")

	testutil.WriteFile(t, localDir, "data.json", `{"local": true}`)
	testutil.GitAdd(t, localDir, "data.json")

	testutil.RunGit(t, localDir, "-c", "commit.gpgsign=false", "commit", "-m", "local checkpoint")

	// Switch back to the default branch
	testutil.RunGit(t, localDir, "checkout", defaultBranch)

	t.Chdir(localDir)

	// Should be a no-op since branch exists locally (no network call).
	// Use a nonexistent path — if it tried to fetch, it would fail.
	require.NoError(t, fetchMetadataBranchIfMissing(ctx, "/nonexistent/repo.git"))
}

// Not parallel: uses t.Chdir()
func TestFetchBranchIfMissing_NoOpWhenBranchNotOnRemote(t *testing.T) {
	ctx := context.Background()

	// Set up a "remote" repo without the checkpoint branch
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")

	// Set up local repo
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	t.Chdir(localDir)

	err := fetchMetadataBranchIfMissing(ctx, remoteDir)
	require.NoError(t, err)

	// Branch should still not exist locally
	assert.False(t, testutil.BranchExists(t, localDir, "entire/checkpoints/v1"))
}

// Not parallel: uses t.Chdir()
func TestResolvePushSettings_NoConfig(t *testing.T) {
	tmpDir := t.TempDir()
	testutil.InitRepo(t, tmpDir)
	testutil.WriteFile(t, tmpDir, "f.txt", "init")
	testutil.GitAdd(t, tmpDir, "f.txt")
	testutil.GitCommit(t, tmpDir, "init")

	// Create settings without checkpoint_remote
	entireDir := filepath.Join(tmpDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true}`),
		0o644,
	))

	t.Chdir(tmpDir)

	ps := resolvePushSettings(t.Context(), "origin")
	assert.Equal(t, "origin", ps.pushTarget())
	assert.False(t, ps.hasCheckpointURL())
	assert.False(t, ps.pushDisabled)
}

// Not parallel: uses t.Chdir()
func TestResolvePushSettings_PushDisabled(t *testing.T) {
	tmpDir := t.TempDir()
	testutil.InitRepo(t, tmpDir)
	testutil.WriteFile(t, tmpDir, "f.txt", "init")
	testutil.GitAdd(t, tmpDir, "f.txt")
	testutil.GitCommit(t, tmpDir, "init")

	entireDir := filepath.Join(tmpDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"push_sessions": false}}`),
		0o644,
	))

	t.Chdir(tmpDir)

	ps := resolvePushSettings(t.Context(), "origin")
	assert.Equal(t, "origin", ps.pushTarget())
	assert.True(t, ps.pushDisabled)
}

// Not parallel: uses t.Chdir()
func TestResolvePushSettings_WithCheckpointRemote_HTTPS(t *testing.T) {
	ctx := context.Background()

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	// Add origin with an HTTPS-style URL
	testutil.RunGit(t, localDir, "remote", "add", "origin", "https://github.com/org/main-repo.git")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	// Seed the local v1 metadata branch so resolvePushSettings finds it and
	// skips fetchMetadataBranchIfMissing. Without it the test fetches the
	// resolved checkpoint URL from github.com for real — slow, flaky, and it
	// triggers the OS keychain credential helper when GitHub returns 401.
	runCheckpointRemoteGit(t, localDir, "branch", paths.MetadataBranchName)

	t.Chdir(localDir)

	ps := resolvePushSettings(ctx, "origin")
	assert.True(t, ps.hasCheckpointURL())
	assert.Equal(t, "https://github.com/org/checkpoints.git", ps.pushTarget())
	assert.False(t, ps.pushDisabled)
}

// Not parallel: uses t.Chdir()
func TestResolvePushSettings_WithCheckpointRemote_SSH(t *testing.T) {
	ctx := context.Background()

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	// Add origin with SSH URL
	testutil.RunGit(t, localDir, "remote", "add", "origin", "git@github.com:org/main-repo.git")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	// Seed the local v1 metadata branch so resolvePushSettings finds it and
	// skips fetchMetadataBranchIfMissing. Without it the test fetches the
	// resolved checkpoint URL from github.com for real — slow, flaky, and it
	// triggers the OS keychain credential helper when GitHub returns 401.
	runCheckpointRemoteGit(t, localDir, "branch", paths.MetadataBranchName)

	t.Chdir(localDir)

	ps := resolvePushSettings(ctx, "origin")
	assert.True(t, ps.hasCheckpointURL())
	assert.Equal(t, "git@github.com:org/checkpoints.git", ps.pushTarget())
}

// Not parallel: uses t.Chdir()
func TestResolvePushSettings_ForkDetection(t *testing.T) {
	ctx := context.Background()

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	// Origin remote owner differs from the configured checkpoint remote owner.
	testutil.RunGit(t, localDir, "remote", "add", "origin", "git@github.com:alice/main-repo.git")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	t.Chdir(localDir)

	ps := resolvePushSettings(ctx, "origin")
	// Should fall back to origin since the remote owner differs (alice != org).
	assert.False(t, ps.hasCheckpointURL())
	assert.Equal(t, "origin", ps.pushTarget())
	assert.False(t, ps.pushDisabled)
}

// Not parallel: uses t.Chdir()
//
// When origin is an entire:// push-through mirror whose forge (gh) matches the
// configured checkpoint provider (github), checkpoints route through the same
// cluster mirror instead of falling back to a direct github.com URL.
func TestResolvePushSettings_WithCheckpointRemote_EntireMirror(t *testing.T) {
	ctx := context.Background()

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	// Origin is an entire:// mirror on cluster app.entire.io for forge gh.
	testutil.RunGit(t, localDir, "remote", "add", "origin", "entire://app.entire.io/gh/org/main-repo")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	// Seed the local v1 metadata branch so resolvePushSettings finds it and
	// skips fetchMetadataBranchIfMissing — which would otherwise invoke the
	// entire:// remote helper against a live cluster.
	runCheckpointRemoteGit(t, localDir, "branch", paths.MetadataBranchName)

	t.Chdir(localDir)

	ps := resolvePushSettings(ctx, "origin")
	assert.True(t, ps.hasCheckpointURL())
	// Keeps the cluster host and forge segment, swaps in the checkpoint repo.
	assert.Equal(t, "entire://app.entire.io/gh/org/checkpoints", ps.pushTarget())
	assert.False(t, ps.pushDisabled)
}

// Not parallel: uses t.Chdir()
//
// When origin is an entire:// mirror of a different forge (et) than the
// configured checkpoint provider (github), an owned store must not route
// through the mirror; it falls back to the provider's canonical host. The
// store is declared in settings.local.json: committed, the et owner could not
// vouch for a github namespace and the store would be refused.
func TestResolvePushSettings_EntireMirrorForgeMismatchFallsBackToProvider(t *testing.T) {
	ctx := context.Background()

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	testutil.RunGit(t, localDir, "remote", "add", "origin", "entire://app.entire.io/et/org/main-repo")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(`{"enabled": true}`), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.local.json"),
		[]byte(`{"strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	// Seed the local v1 branch so the provider-host fallback URL isn't fetched
	// from github.com for real.
	runCheckpointRemoteGit(t, localDir, "branch", paths.MetadataBranchName)

	t.Chdir(localDir)

	ps := resolvePushSettings(ctx, "origin")
	assert.True(t, ps.hasCheckpointURL())
	// Provider host over SSH (default transport), not the non-matching mirror.
	assert.Equal(t, "git@github.com:org/checkpoints.git", ps.pushTarget())
	assert.False(t, ps.pushDisabled)
}

// Not parallel: uses t.Chdir()
func TestResolvePushSettings_CheckpointURLDoesNotAffectRemoteField(t *testing.T) {
	ctx := context.Background()

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	// Add origin with HTTPS URL
	testutil.RunGit(t, localDir, "remote", "add", "origin", "https://github.com/org/main-repo.git")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	// Seed the local v1 metadata branch so resolvePushSettings finds it and
	// skips fetchMetadataBranchIfMissing. Without it the test fetches the
	// resolved checkpoint URL from github.com for real — slow, flaky, and it
	// triggers the OS keychain credential helper when GitHub returns 401.
	runCheckpointRemoteGit(t, localDir, "branch", paths.MetadataBranchName)

	t.Chdir(localDir)

	ps := resolvePushSettings(ctx, "origin")

	// pushTarget() returns the checkpoint URL for checkpoint branches
	assert.Equal(t, "https://github.com/org/checkpoints.git", ps.pushTarget())
	// remote field is unchanged — trails should use this
	assert.Equal(t, "origin", ps.remote)
}

// Not parallel: uses t.Chdir()
func TestResolvePushSettings_LegacyStringConfigIgnored(t *testing.T) {
	tmpDir := t.TempDir()
	testutil.InitRepo(t, tmpDir)
	testutil.WriteFile(t, tmpDir, "f.txt", "init")
	testutil.GitAdd(t, tmpDir, "f.txt")
	testutil.GitCommit(t, tmpDir, "init")

	// Legacy string format should be ignored
	entireDir := filepath.Join(tmpDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": "git@github.com:org/repo.git"}}`),
		0o644,
	))

	t.Chdir(tmpDir)

	ps := resolvePushSettings(t.Context(), "origin")
	assert.False(t, ps.hasCheckpointURL())
	assert.Equal(t, "origin", ps.pushTarget())
}

// Not parallel: uses t.Chdir()
func TestFetchURL_ReturnsCheckpointRemoteURL(t *testing.T) {
	ctx := context.Background()

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	testutil.RunGit(t, localDir, "remote", "add", "origin", "git@github.com:org/main-repo.git")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	t.Chdir(localDir)

	configured := remote.Configured(ctx)
	assert.True(t, configured)

	url, err := remote.FetchURL(ctx)
	require.NoError(t, err)
	assert.Equal(t, "git@github.com:org/checkpoints.git", url)
}

// Not parallel: uses t.Chdir()
func TestConfigured_NoCheckpointRemote(t *testing.T) {
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true}`),
		0o644,
	))

	t.Chdir(localDir)

	configured := remote.Configured(t.Context())
	assert.False(t, configured)
}

// Not parallel: uses t.Chdir()
// Both directions share one ownership rule: a committed checkpoint_remote whose
// owner does not match the repo's own remotes arrived with the clone, and it
// must select neither where checkpoints are pushed nor where local checkpoint
// refs are populated from. FetchURL previously skipped the check on the
// reasoning that reading is always safe, which left an inherited setting in
// control of the fetch source; .entire/settings.local.json is the escape hatch
// for a checkpoint repo that is genuinely ours under a different owner.
func TestFetchURL_AppliesOwnerMismatchCheck(t *testing.T) {
	ctx := context.Background()

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	// Origin remote owner differs from checkpoint remote owner (alice != org).
	testutil.RunGit(t, localDir, "remote", "add", "origin", "git@github.com:alice/main-repo.git")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	t.Chdir(localDir)

	configured := remote.Configured(ctx)
	assert.True(t, configured)

	// FetchURL rejects the owner mismatch the same way resolvePushSettings
	// does, falling back to origin instead of the inherited checkpoint repo.
	url, err := remote.FetchURL(ctx)
	require.NoError(t, err)
	assert.Equal(t, "git@github.com:alice/main-repo.git", url)

	// The push side rejects the same config.
	ps := resolvePushSettings(ctx, "origin")
	assert.False(t, ps.hasCheckpointURL(), "resolvePushSettings should reject an origin with a different owner")
}

// Not parallel: uses t.Chdir()
func TestFetchMetadataBranch_FetchesAndCreatesLocalBranch(t *testing.T) {
	ctx := context.Background()

	// Set up a "remote" repo with entire/checkpoints/v1
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")

	defaultBranch := strings.TrimSpace(testutil.RunGit(t, remoteDir, "rev-parse", "--abbrev-ref", "HEAD"))

	testutil.RunGit(t, remoteDir, "checkout", "--orphan", "entire/checkpoints/v1")

	testutil.RunGit(t, remoteDir, "rm", "-rf", ".")

	testutil.WriteFile(t, remoteDir, "metadata.json", `{"test": true}`)
	testutil.GitAdd(t, remoteDir, "metadata.json")

	testutil.RunGit(t, remoteDir, "-c", "commit.gpgsign=false", "commit", "-m", "checkpoint data")

	testutil.RunGit(t, remoteDir, "checkout", defaultBranch)

	// Set up local repo
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	t.Chdir(localDir)

	// Branch doesn't exist yet
	assert.False(t, testutil.BranchExists(t, localDir, "entire/checkpoints/v1"))

	// Fetch from "remote" (local path)
	require.NoError(t, FetchMetadataBranch(ctx, remoteDir))

	// Branch should now exist
	assert.True(t, testutil.BranchExists(t, localDir, "entire/checkpoints/v1"))

	// Temp ref should be cleaned up
	assert.False(t, testutil.BranchExists(t, localDir, "refs/entire-fetch-tmp/entire/checkpoints/v1"))
}

// Not parallel: uses t.Chdir()
func TestFetchMetadataBranch_UpdatesExistingLocalBranch(t *testing.T) {
	ctx := context.Background()

	// Set up a "remote" repo with entire/checkpoints/v1
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")

	defaultBranch := strings.TrimSpace(testutil.RunGit(t, remoteDir, "rev-parse", "--abbrev-ref", "HEAD"))

	testutil.RunGit(t, remoteDir, "checkout", "--orphan", "entire/checkpoints/v1")

	testutil.RunGit(t, remoteDir, "rm", "-rf", ".")

	testutil.WriteFile(t, remoteDir, "metadata.json", `{"version": 1}`)
	testutil.GitAdd(t, remoteDir, "metadata.json")
	testutil.RunGit(t, remoteDir, "-c", "commit.gpgsign=false", "commit", "-m", "v1")

	testutil.RunGit(t, remoteDir, "checkout", defaultBranch)

	// Set up local repo and fetch once
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()

	require.NoError(t, FetchMetadataBranch(ctx, remoteDir))

	// Record initial hash
	hash1 := strings.TrimSpace(testutil.RunGit(t, localDir, "rev-parse", "entire/checkpoints/v1"))

	// Add a second commit on the remote
	testutil.RunGit(t, remoteDir, "checkout", "entire/checkpoints/v1")

	testutil.WriteFile(t, remoteDir, "metadata.json", `{"version": 2}`)
	testutil.GitAdd(t, remoteDir, "metadata.json")
	testutil.RunGit(t, remoteDir, "-c", "commit.gpgsign=false", "commit", "-m", "v2")

	testutil.RunGit(t, remoteDir, "checkout", defaultBranch)

	// Fetch again — should update local branch
	require.NoError(t, FetchMetadataBranch(ctx, remoteDir))

	hash2 := strings.TrimSpace(testutil.RunGit(t, localDir, "rev-parse", "entire/checkpoints/v1"))

	assert.NotEqual(t, hash1, hash2, "FetchMetadataBranch should update existing local branch to new remote tip")
}

// TestFetchMetadataBranch_DoesNotRewindLocalAhead verifies that calling
// FetchMetadataBranch with a remote whose entire/checkpoints/v1 is at commit A
// does NOT rewind a local branch that is ahead at commit B (A's descendant).
// The buggy version unconditionally SetReferences local := tmpRef.Hash(),
// orphaning locally-committed-but-unpushed checkpoints.
//
// Not parallel: uses t.Chdir().
func TestFetchMetadataBranch_DoesNotRewindLocalAhead(t *testing.T) {
	ctx := context.Background()

	// Set up remote with metadata branch at commit A.
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")

	defaultBranch := strings.TrimSpace(testutil.RunGit(t, remoteDir, "rev-parse", "--abbrev-ref", "HEAD"))

	testutil.RunGit(t, remoteDir, "checkout", "--orphan", "entire/checkpoints/v1")

	testutil.RunGit(t, remoteDir, "rm", "-rf", ".")

	testutil.WriteFile(t, remoteDir, "metadata.json", `{"checkpoint": "A"}`)
	testutil.GitAdd(t, remoteDir, "metadata.json")
	testutil.RunGit(t, remoteDir, "-c", "commit.gpgsign=false", "commit", "-m", "checkpoint A")

	testutil.RunGit(t, remoteDir, "checkout", defaultBranch)

	// Set up local repo and fetch once so local metadata branch is at A.
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	t.Chdir(localDir)

	require.NoError(t, FetchMetadataBranch(ctx, remoteDir))

	aHash := strings.TrimSpace(testutil.RunGit(t, localDir, "rev-parse", "entire/checkpoints/v1"))

	// Advance local metadata branch to B (ahead of remote), without pushing.
	testutil.RunGit(t, localDir, "checkout", "entire/checkpoints/v1")

	testutil.WriteFile(t, localDir, "metadata.json", `{"checkpoint": "B"}`)
	testutil.GitAdd(t, localDir, "metadata.json")
	testutil.RunGit(t, localDir, "-c", "commit.gpgsign=false", "commit", "-m", "checkpoint B")

	bHash := strings.TrimSpace(testutil.RunGit(t, localDir, "rev-parse", "entire/checkpoints/v1"))
	require.NotEqual(t, aHash, bHash, "test setup: local should have advanced beyond remote tip")

	// Go back to default branch — matches how the CLI runs this codepath.
	testutil.RunGit(t, localDir, "checkout", defaultBranch)

	// Fetch again — must NOT rewind local from B to A.
	require.NoError(t, FetchMetadataBranch(ctx, remoteDir))

	afterHash := strings.TrimSpace(testutil.RunGit(t, localDir, "rev-parse", "entire/checkpoints/v1"))

	assert.Equal(t, bHash, afterHash,
		"FetchMetadataBranch must not rewind locally-ahead metadata branch; expected %s (B), got %s (A=%s)",
		bHash, afterHash, aHash)
}

// TestFetchMetadataBranch_DivergedPreservesLocalCheckpoint verifies that a
// metadata fetch used by read paths does not replace a diverged local branch
// with the remote tip. In the real failure mode, local has checkpoint B and
// remote has checkpoint C, both based on checkpoint A; fetching remote metadata
// must preserve B so a later push can replay it onto C.
//
// Not parallel: uses os.Chdir().
func TestFetchMetadataBranch_DivergedPreservesLocalCheckpoint(t *testing.T) {
	ctx := context.Background()

	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	remoteDefaultBranch := checkpointRemoteCurrentBranch(t, remoteDir)

	runCheckpointRemoteGit(t, remoteDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, remoteDir, "rm", "-rf", ".")
	commitCheckpointRemoteMetadata(t, remoteDir, "aaaaaaaaaaaa", "base")
	runCheckpointRemoteGit(t, remoteDir, "checkout", remoteDefaultBranch)

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	localDefaultBranch := checkpointRemoteCurrentBranch(t, localDir)
	t.Chdir(localDir)

	require.NoError(t, FetchMetadataBranch(ctx, remoteDir))
	aHash := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)

	// Local advances to B without pushing.
	runCheckpointRemoteGit(t, localDir, "checkout", paths.MetadataBranchName)
	commitCheckpointRemoteMetadata(t, localDir, "bbbbbbbbbbbb", "local-only")
	bHash := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)
	require.NotEqual(t, aHash, bHash, "test setup: local checkpoint branch should advance to B")
	runCheckpointRemoteGit(t, localDir, "checkout", localDefaultBranch)

	// Remote independently advances from A to C.
	runCheckpointRemoteGit(t, remoteDir, "checkout", paths.MetadataBranchName)
	commitCheckpointRemoteMetadata(t, remoteDir, "cccccccccccc", "remote-only")
	cHash := checkpointRemoteRevParse(t, remoteDir, paths.MetadataBranchName)
	require.NotEqual(t, aHash, cHash, "test setup: remote checkpoint branch should advance to C")
	require.NotEqual(t, bHash, cHash, "test setup: local and remote tips should diverge")
	runCheckpointRemoteGit(t, remoteDir, "checkout", remoteDefaultBranch)

	require.NoError(t, FetchMetadataBranch(ctx, remoteDir))

	files := checkpointRemoteMetadataFiles(t, localDir)
	assert.Contains(t, files, "aa/aaaaaaaaaa/metadata.json", "base checkpoint should be preserved")
	assert.Contains(t, files, "cc/cccccccccc/metadata.json", "remote checkpoint should be present after fetch")
	assert.Contains(t, files, "bb/bbbbbbbbbb/metadata.json", "local-only checkpoint should be preserved after diverged metadata fetch")

	afterHash := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)
	assert.Equal(t, cHash, checkpointRemoteRevParse(t, localDir, afterHash+"^"),
		"diverged fetch promotion should replay local commits directly onto the fetched remote tip")
}

// TestFetchMetadataBranch_DisconnectedPreservesLocalCheckpoint verifies the
// safety fallback when the local and fetched checkpoint branches share no
// ancestry. There is no previous base to compute, so all local checkpoint
// commits are replayed onto the fetched tip instead of replacing local state.
//
// Not parallel: uses os.Chdir().
func TestFetchMetadataBranch_DisconnectedPreservesLocalCheckpoint(t *testing.T) {
	ctx := context.Background()

	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	remoteDefaultBranch := checkpointRemoteCurrentBranch(t, remoteDir)

	runCheckpointRemoteGit(t, remoteDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, remoteDir, "rm", "-rf", ".")
	commitCheckpointRemoteMetadata(t, remoteDir, "aaaaaaaaaaaa", "old-base")
	runCheckpointRemoteGit(t, remoteDir, "checkout", remoteDefaultBranch)

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	localDefaultBranch := checkpointRemoteCurrentBranch(t, localDir)
	t.Chdir(localDir)

	require.NoError(t, FetchMetadataBranch(ctx, remoteDir))
	runCheckpointRemoteGit(t, localDir, "checkout", paths.MetadataBranchName)
	commitCheckpointRemoteMetadata(t, localDir, "bbbbbbbbbbbb", "local-only")
	runCheckpointRemoteGit(t, localDir, "checkout", localDefaultBranch)

	// Replace the remote checkpoint branch with an unrelated orphan history.
	runCheckpointRemoteGit(t, remoteDir, "checkout", "--orphan", "replacement-checkpoints")
	runCheckpointRemoteGit(t, remoteDir, "rm", "-rf", ".")
	commitCheckpointRemoteMetadata(t, remoteDir, "cccccccccccc", "remote-rewrite")
	runCheckpointRemoteGit(t, remoteDir, "branch", "-M", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, remoteDir, "checkout", remoteDefaultBranch)

	require.NoError(t, FetchMetadataBranch(ctx, remoteDir))

	files := checkpointRemoteMetadataFiles(t, localDir)
	assert.Contains(t, files, "cc/cccccccccc/metadata.json", "rewritten remote checkpoint should be present after fetch")
	assert.Contains(t, files, "bb/bbbbbbbbbb/metadata.json", "local-only checkpoint should be replayed when there is no common ancestor")
}

// TestEnsurePrimaryRef_FetchesFromCheckpointRemoteInsteadOfOrphan reproduces
// issue #1374: enabling Entire on a second device where a checkpoint_remote is
// configured and already holds entire/checkpoints/v1 must fetch that branch
// rather than creating an empty orphan (which hides existing checkpoints and is
// later rejected non-fast-forward).
//
// Not parallel: uses t.Chdir().
func TestEnsurePrimaryRef_FetchesFromCheckpointRemoteInsteadOfOrphan(t *testing.T) {
	ctx := context.Background()

	// Checkpoint remote: a repo that already holds entire/checkpoints/v1 with a
	// real (non-empty) commit — models the branch created on device A.
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	remoteDefaultBranch := checkpointRemoteCurrentBranch(t, remoteDir)

	runCheckpointRemoteGit(t, remoteDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, remoteDir, "rm", "-rf", ".")
	commitCheckpointRemoteMetadata(t, remoteDir, "aaaaaaaaaaaa", "device-a")
	runCheckpointRemoteGit(t, remoteDir, "checkout", remoteDefaultBranch)
	remoteTip := checkpointRemoteRevParse(t, remoteDir, paths.MetadataBranchName)

	// Local repo (device B): origin points at the main repo and a separate
	// checkpoint_remote is configured; the local metadata branch does not exist.
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	runCheckpointRemoteGit(t, localDir, "remote", "add", "origin", "git@github.com:org/main-repo.git")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	// The SSH origin + github checkpoint_remote resolves (via remote.FetchURL)
	// to git@github.com:org/checkpoints.git. Redirect that derived URL to the
	// local file:// remote so the real fetch path runs hermetically.
	redirectGitURL(t, localDir, "git@github.com:org/checkpoints.git", "file://"+remoteDir)

	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()

	// Sanity: derivation produces the URL we redirected.
	url, err := remote.FetchURL(ctx)
	require.NoError(t, err)
	require.Equal(t, "git@github.com:org/checkpoints.git", url)

	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	defer repo.Close()

	// Only an explicit setup flow (WithCheckpointRemoteBootstrap) is allowed
	// to fetch from the checkpoint remote here — see
	// TestEnsurePrimaryRef_SkipsCheckpointRemoteBootstrapOutsideEnableFlow for
	// the per-turn hot-path behavior.
	require.NoError(t, EnsurePrimaryRef(WithCheckpointRemoteBootstrap(ctx), repo))

	// The local metadata branch must now match the checkpoint remote's tip,
	// not a fresh empty orphan.
	localTip := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)
	assert.Equal(t, remoteTip, localTip,
		"EnsurePrimaryRef must fetch entire/checkpoints/v1 from the configured checkpoint_remote instead of creating an empty orphan")

	// And it must carry the real checkpoint data (proving it is not an empty tree).
	files := checkpointRemoteMetadataFiles(t, localDir)
	assert.Contains(t, files, "aa/aaaaaaaaaa/"+paths.MetadataFileName,
		"the bootstrapped branch should contain the checkpoint committed on the remote")
}

// TestEnsurePrimaryRef_ReplacesExistingEmptyOrphanFromCheckpointRemote verifies
// that a *pre-existing* local empty orphan (the exact shape a pre-#1374
// `entire enable` left behind) is still healed on a later run of an explicit
// setup flow, not just the "local ref missing entirely" case. Origin does not
// track Primary here (checkpoint_remote strategy), so remoteRef is nil and the
// only recovery path is fetching from the configured checkpoint_remote.
func TestEnsurePrimaryRef_ReplacesExistingEmptyOrphanFromCheckpointRemote(t *testing.T) {
	ctx := context.Background()

	// Checkpoint remote: a repo that already holds entire/checkpoints/v1 with a
	// real (non-empty) commit — models the branch created on device A.
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	remoteDefaultBranch := checkpointRemoteCurrentBranch(t, remoteDir)

	runCheckpointRemoteGit(t, remoteDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, remoteDir, "rm", "-rf", ".")
	commitCheckpointRemoteMetadata(t, remoteDir, "aaaaaaaaaaaa", "device-a")
	runCheckpointRemoteGit(t, remoteDir, "checkout", remoteDefaultBranch)
	remoteTip := checkpointRemoteRevParse(t, remoteDir, paths.MetadataBranchName)

	// Local repo (device B): origin points at the main repo and a separate
	// checkpoint_remote is configured. Unlike the "missing ref" test above, this
	// device already has a local empty orphan on entire/checkpoints/v1 — the
	// state left behind by the pre-#1374 `entire enable` before this fix existed.
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	runCheckpointRemoteGit(t, localDir, "remote", "add", "origin", "git@github.com:org/main-repo.git")
	runCheckpointRemoteGit(t, localDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, localDir, "rm", "-rf", ".")
	runCheckpointRemoteGit(t, localDir, "commit", "--allow-empty", "-m", "Initialize metadata ref")
	runCheckpointRemoteGit(t, localDir, "checkout", remoteDefaultBranch)

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	// The SSH origin + github checkpoint_remote resolves (via remote.FetchURL)
	// to git@github.com:org/checkpoints.git. Redirect that derived URL to the
	// local file:// remote so the real fetch path runs hermetically.
	redirectGitURL(t, localDir, "git@github.com:org/checkpoints.git", "file://"+remoteDir)

	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()

	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	defer repo.Close()

	// Re-running `entire enable` (explicit setup flow) after upgrading past
	// #1374 must still recover the real branch, even though a local ref already
	// exists — it must not return early just because localRef was found.
	require.NoError(t, EnsurePrimaryRef(WithCheckpointRemoteBootstrap(ctx), repo))

	localTip := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)
	assert.Equal(t, remoteTip, localTip,
		"EnsurePrimaryRef must heal a pre-existing empty orphan by fetching from checkpoint_remote")

	files := checkpointRemoteMetadataFiles(t, localDir)
	assert.Contains(t, files, "aa/aaaaaaaaaa/"+paths.MetadataFileName,
		"the healed branch should contain the checkpoint committed on the remote")
}

// TestEnsurePrimaryRef_SkipsCheckpointRemoteBootstrapOutsideEnableFlow verifies
// that EnsurePrimaryRef never fetches from a configured checkpoint_remote
// unless the caller explicitly opts in via WithCheckpointRemoteBootstrap. This
// models the per-turn hook hot path (EnsureSetup runs synchronously on every
// TurnStart hook, which has a hard execution timeout): steady-state must stay
// network-free even when a checkpoint_remote with real data is configured.
func TestEnsurePrimaryRef_SkipsCheckpointRemoteBootstrapOutsideEnableFlow(t *testing.T) {
	ctx := context.Background()

	// Checkpoint remote: a repo that already holds entire/checkpoints/v1 with a
	// real (non-empty) commit — models the branch created on device A.
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	remoteDefaultBranch := checkpointRemoteCurrentBranch(t, remoteDir)

	runCheckpointRemoteGit(t, remoteDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, remoteDir, "rm", "-rf", ".")
	commitCheckpointRemoteMetadata(t, remoteDir, "aaaaaaaaaaaa", "device-a")
	runCheckpointRemoteGit(t, remoteDir, "checkout", remoteDefaultBranch)

	// Local repo: origin points at the main repo and a separate
	// checkpoint_remote is configured; the local metadata branch does not exist.
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	runCheckpointRemoteGit(t, localDir, "remote", "add", "origin", "git@github.com:org/main-repo.git")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	// Redirect the derived checkpoint_remote URL to the local file:// remote.
	// If EnsurePrimaryRef were to fetch here, this hermetic redirect would let
	// it succeed — so a passing test proves the fetch was skipped, not merely
	// that it failed silently.
	redirectGitURL(t, localDir, "git@github.com:org/checkpoints.git", "file://"+remoteDir)

	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()

	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	defer repo.Close()

	// No WithCheckpointRemoteBootstrap here — steady-state per-turn path.
	require.NoError(t, EnsurePrimaryRef(ctx, repo))

	// The local metadata branch must be a fresh empty orphan, not the fetched
	// checkpoint remote data: the network fetch must never have happened.
	files := checkpointRemoteMetadataFiles(t, localDir)
	assert.NotContains(t, files, "aa/aaaaaaaaaa/"+paths.MetadataFileName,
		"EnsurePrimaryRef must not fetch from checkpoint_remote outside an explicit enable flow")
}

// TestEnsurePrimaryRef_OfflineCheckpointRemoteFallsBackToOrphan verifies that
// even in an explicit setup flow (WithCheckpointRemoteBootstrap), an
// unreachable checkpoint_remote does not fail EnsurePrimaryRef or hang the
// caller — it must fall back to creating the empty orphan, matching the
// pre-existing offline/no-remote behavior.
func TestEnsurePrimaryRef_OfflineCheckpointRemoteFallsBackToOrphan(t *testing.T) {
	ctx := context.Background()

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	runCheckpointRemoteGit(t, localDir, "remote", "add", "origin", "git@github.com:org/main-repo.git")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	// Redirect the derived checkpoint_remote URL to a nonexistent local path
	// so the fetch fails fast (no network access, no hang) rather than
	// exercising the real 30s timeout.
	redirectGitURL(t, localDir, "git@github.com:org/checkpoints.git", "file:///nonexistent/checkpoints.git")

	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()

	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	defer repo.Close()

	require.NoError(t, EnsurePrimaryRef(WithCheckpointRemoteBootstrap(ctx), repo),
		"EnsurePrimaryRef must not fail when the checkpoint remote is unreachable")

	ref, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err, "empty orphan fallback must still be created")
	commit, err := repo.CommitObject(ref.Hash())
	require.NoError(t, err)
	tree, err := commit.Tree()
	require.NoError(t, err)
	assert.Empty(t, tree.Entries, "expected empty orphan fallback when checkpoint remote is unreachable")
}

// TestURLTargetsCheckpointRepo verifies the issue #1374 guard that distinguishes a
// derived checkpoint URL from remote.FetchURL's silent origin fallback: only URLs
// whose owner/repo match the configured checkpoint repo (host-agnostic,
// case-insensitive) are accepted.
func TestURLTargetsCheckpointRepo(t *testing.T) {
	t.Parallel()

	config := &settings.CheckpointRemoteConfig{Provider: "github", Repo: "org/checkpoints"}

	tests := []struct {
		name string
		url  string
		want bool
	}{
		{"HTTPS checkpoint repo", "https://github.com/org/checkpoints.git", true},
		{"SSH checkpoint repo", "git@github.com:org/checkpoints.git", true},
		{"enterprise host, same repo path", "https://github.example.com/org/checkpoints.git", true},
		{"case-insensitive owner/repo", "https://github.com/Org/Checkpoints.git", true},
		{"origin fallback (different repo)", "https://github.com/org/main-repo.git", false},
		{"different owner", "https://github.com/other/checkpoints.git", false},
		{"unparseable url", "not a url", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, urlTargetsCheckpointRepo(tt.url, config))
		})
	}
}

// TestEnsurePrimaryRef_CheckpointRemoteTakesPrecedenceOverOrigin verifies issue
// #1374: when a checkpoint_remote is configured, EnsurePrimaryRef adopts its branch
// even when a stale origin/entire/checkpoints/v1 tracking ref is present. Origin is
// no longer the authoritative checkpoint store, so it must not be seeded from.
//
// Not parallel: uses t.Chdir().
func TestEnsurePrimaryRef_CheckpointRemoteTakesPrecedenceOverOrigin(t *testing.T) {
	ctx := context.Background()

	// Checkpoint remote holds the authoritative checkpoint.
	checkpointRemoteDir := t.TempDir()
	testutil.InitRepo(t, checkpointRemoteDir)
	testutil.WriteFile(t, checkpointRemoteDir, "f.txt", "init")
	testutil.GitAdd(t, checkpointRemoteDir, "f.txt")
	testutil.GitCommit(t, checkpointRemoteDir, "init")
	cpDefault := checkpointRemoteCurrentBranch(t, checkpointRemoteDir)
	runCheckpointRemoteGit(t, checkpointRemoteDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, checkpointRemoteDir, "rm", "-rf", ".")
	commitCheckpointRemoteMetadata(t, checkpointRemoteDir, "aaaaaaaaaaaa", "authoritative")
	runCheckpointRemoteGit(t, checkpointRemoteDir, "checkout", cpDefault)
	cpTip := checkpointRemoteRevParse(t, checkpointRemoteDir, paths.MetadataBranchName)

	// Origin holds a different, stale checkpoint branch.
	originDir := t.TempDir()
	testutil.InitRepo(t, originDir)
	testutil.WriteFile(t, originDir, "f.txt", "init")
	testutil.GitAdd(t, originDir, "f.txt")
	testutil.GitCommit(t, originDir, "init")
	originDefault := checkpointRemoteCurrentBranch(t, originDir)
	runCheckpointRemoteGit(t, originDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, originDir, "rm", "-rf", ".")
	commitCheckpointRemoteMetadata(t, originDir, "bbbbbbbbbbbb", "stale")
	runCheckpointRemoteGit(t, originDir, "checkout", originDefault)

	// Local repo (device B): fetch origin so a stale origin tracking ref exists,
	// then repoint origin at an SSH URL so FetchURL derives the github checkpoint
	// URL. The stale tracking ref and its objects survive the set-url.
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	runCheckpointRemoteGit(t, localDir, "remote", "add", "origin", "file://"+originDir)
	runCheckpointRemoteGit(t, localDir, "fetch", "origin")
	runCheckpointRemoteGit(t, localDir, "remote", "set-url", "origin", "git@github.com:org/main-repo.git")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, paths.SettingsFileName),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))

	// The SSH origin + github checkpoint_remote resolves (via remote.FetchURL) to
	// git@github.com:org/checkpoints.git. Redirect that derived URL to the local
	// checkpoint remote so the real fetch path runs hermetically.
	redirectGitURL(t, localDir, "git@github.com:org/checkpoints.git", "file://"+checkpointRemoteDir)

	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()

	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	defer repo.Close()

	// Sanity: the stale origin tracking ref exists and differs from the remote.
	originRef, err := repo.Reference(plumbing.NewRemoteReferenceName("origin", paths.MetadataBranchName), true)
	require.NoError(t, err, "test setup: origin tracking ref should exist")
	require.NotEqual(t, cpTip, originRef.Hash().String(), "test setup: origin must differ from checkpoint remote")

	require.NoError(t, EnsurePrimaryRef(WithCheckpointRemoteBootstrap(ctx), repo))

	got := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)
	assert.Equal(t, cpTip, got, "local branch should adopt the checkpoint remote, not the stale origin ref")
	files := checkpointRemoteMetadataFiles(t, localDir)
	assert.Contains(t, files, "aa/aaaaaaaaaa/"+paths.MetadataFileName, "authoritative checkpoint-remote data should be present")
	assert.NotContains(t, files, "bb/bbbbbbbbbb/"+paths.MetadataFileName, "stale origin data must not be adopted")
}

// TestEnsurePrimaryRef_HealsVercelOnlyOrphanFromCheckpointRemote verifies the issue
// #1374 heal covers a local metadata branch carrying only vercel.json — the
// orphan-init state in a vercel-enabled repo. A literal empty-tree check skipped it
// (the tree is not empty), leaving those devices divergent forever.
//
// Not parallel: uses t.Chdir().
func TestEnsurePrimaryRef_HealsVercelOnlyOrphanFromCheckpointRemote(t *testing.T) {
	ctx := context.Background()

	// Checkpoint remote holds the authoritative checkpoint.
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	remoteDefault := checkpointRemoteCurrentBranch(t, remoteDir)
	runCheckpointRemoteGit(t, remoteDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, remoteDir, "rm", "-rf", ".")
	commitCheckpointRemoteMetadata(t, remoteDir, "aaaaaaaaaaaa", "device-a")
	runCheckpointRemoteGit(t, remoteDir, "checkout", remoteDefault)
	remoteTip := checkpointRemoteRevParse(t, remoteDir, paths.MetadataBranchName)

	// Local repo (device B): a local orphan carrying only vercel.json — the
	// vercel-enabled bug state left behind by orphan initialization.
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	runCheckpointRemoteGit(t, localDir, "remote", "add", "origin", "git@github.com:org/main-repo.git")
	localDefault := checkpointRemoteCurrentBranch(t, localDir)
	runCheckpointRemoteGit(t, localDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, localDir, "rm", "-rf", ".")
	testutil.WriteFile(t, localDir, vercelconfig.FileName, `{"git":{"deploymentEnabled":{"entire/**":false}}}`)
	runCheckpointRemoteGit(t, localDir, "add", vercelconfig.FileName)
	runCheckpointRemoteGit(t, localDir, "commit", "-m", "Initialize metadata branch")
	runCheckpointRemoteGit(t, localDir, "checkout", localDefault)

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, paths.SettingsFileName),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))
	redirectGitURL(t, localDir, "git@github.com:org/checkpoints.git", "file://"+remoteDir)

	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()

	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	defer repo.Close()

	vercelOnlyTip := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)
	require.NotEqual(t, remoteTip, vercelOnlyTip, "test setup: vercel-only orphan must differ from remote tip")

	require.NoError(t, EnsurePrimaryRef(WithCheckpointRemoteBootstrap(ctx), repo))

	healed := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)
	assert.Equal(t, remoteTip, healed,
		"a vercel.json-only orphan should be treated as un-initialized and healed to the exact remote tip")
	files := checkpointRemoteMetadataFiles(t, localDir)
	assert.Contains(t, files, "aa/aaaaaaaaaa/"+paths.MetadataFileName, "the healed branch should contain the checkpoint remote data")
}

// redirectGitURL appends a git `url.<replacement>.insteadOf = <match>` rule to
// the repo-local config so any git operation on matchURL is transparently
// rewritten to replacementURL. This lets tests point a derived remote URL at a
// local file:// repository with no network access. Repo-local config is honored
// regardless of the ambient GIT_CONFIG_* environment.
func redirectGitURL(t *testing.T, repoDir, matchURL, replacementURL string) { //nolint:unparam // matchURL happens to be the same derived checkpoint_remote URL across current callers; kept parameterized for test clarity and future callers with a different remote shape
	t.Helper()
	configPath := filepath.Join(repoDir, ".git", "config")
	f, err := os.OpenFile(configPath, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	_, err = fmt.Fprintf(f, "\n[url %q]\n\tinsteadOf = %s\n", replacementURL, matchURL)
	require.NoError(t, err)
}

func runCheckpointRemoteGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	testutil.RunGit(t, dir, args...)
}

func checkpointRemoteCurrentBranch(t *testing.T, dir string) string {
	t.Helper()
	return checkpointRemoteGitOutput(t, dir, "rev-parse", "--abbrev-ref", "HEAD")
}

func checkpointRemoteRevParse(t *testing.T, dir, rev string) string {
	t.Helper()
	return checkpointRemoteGitOutput(t, dir, "rev-parse", rev)
}

func commitCheckpointRemoteMetadata(t *testing.T, dir, checkpointID, label string) {
	t.Helper()
	checkpointDir := filepath.Join(dir, checkpointID[:2], checkpointID[2:])
	require.NoError(t, os.MkdirAll(checkpointDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(checkpointDir, paths.MetadataFileName),
		[]byte(fmt.Sprintf(`{"checkpoint_id":%q}`, checkpointID)),
		0o644,
	))
	runCheckpointRemoteGit(t, dir, "add", ".")
	runCheckpointRemoteGit(t, dir, "commit", "-m", "Checkpoint: "+checkpointID+" "+label)
}

func checkpointRemoteMetadataFiles(t *testing.T, dir string) string {
	t.Helper()
	return testutil.RunGit(t, dir, "ls-tree", "-r", "--name-only", "refs/heads/"+paths.MetadataBranchName)
}

// checkpointRemoteWithV1 builds a checkpoint remote holding entire/checkpoints/v1
// with one real checkpoint, and returns its directory. Used by the git-refs
// bootstrap-skip tests, where the remote must be genuinely fetchable so a
// passing assertion proves the fetch was skipped rather than that it failed.
func checkpointRemoteWithV1(t *testing.T) string {
	t.Helper()
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	defaultBranch := checkpointRemoteCurrentBranch(t, remoteDir)

	runCheckpointRemoteGit(t, remoteDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, remoteDir, "rm", "-rf", ".")
	commitCheckpointRemoteMetadata(t, remoteDir, "aaaaaaaaaaaa", "device-a")
	runCheckpointRemoteGit(t, remoteDir, "checkout", defaultBranch)
	return remoteDir
}

// gitRefsPrimaryLocalRepo builds a local repo configured with a github
// checkpoint_remote and the git-refs primary backend, with the derived
// checkpoint URL redirected at remoteDir so any fetch would succeed.
func checkpointRemoteLocalRepo(t *testing.T, remoteDir, settingsJSON string) string {
	t.Helper()
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	runCheckpointRemoteGit(t, localDir, "remote", "add", "origin", "git@github.com:org/main-repo.git")

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(settingsJSON), 0o644))

	// A hermetic redirect that WOULD serve the branch: a test asserting the
	// branch is absent therefore proves the fetch never ran, not that it ran
	// and failed.
	redirectGitURL(t, localDir, "git@github.com:org/checkpoints.git", "file://"+remoteDir)
	return localDir
}

// gitRefsPrimaryLocalRepo is checkpointRemoteLocalRepo with the git-refs primary
// selected in settings.
func gitRefsPrimaryLocalRepo(t *testing.T, remoteDir string) string {
	t.Helper()
	return checkpointRemoteLocalRepo(t, remoteDir,
		`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}, "checkpoints": {"primary": {"type": "git-refs"}}}`)
}

// TestEnsurePrimaryRef_SkipsCheckpointRemoteBootstrapUnderGitRefsPrimary pins that
// `entire enable` does not eagerly clone the v1 metadata branch when the git-refs
// backend is primary. That backend never writes v1, so there is no local orphan
// that could diverge from the remote — the only thing the bootstrap exists to
// prevent — while v1 carries the full legacy transcript history, making the fetch
// arbitrarily expensive on a real checkpoint remote.
//
// Note this is an explicit enable flow (WithCheckpointRemoteBootstrap), unlike
// TestEnsurePrimaryRef_SkipsCheckpointRemoteBootstrapOutsideEnableFlow: the
// backend, not the calling context, is what suppresses the fetch here.
func TestEnsurePrimaryRef_SkipsCheckpointRemoteBootstrapUnderGitRefsPrimary(t *testing.T) {
	ctx := context.Background()

	remoteDir := checkpointRemoteWithV1(t)
	localDir := gitRefsPrimaryLocalRepo(t, remoteDir)

	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()

	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	defer repo.Close()

	require.NoError(t, EnsurePrimaryRef(WithCheckpointRemoteBootstrap(ctx), repo))

	// A bootstrap fetch would have created the local v1 ref at the remote's tip.
	// Under git-refs no v1 ref should exist at all: not fetched, and not seeded
	// as an empty orphan either.
	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.ErrorIs(t, err, plumbing.ErrReferenceNotFound,
		"EnsurePrimaryRef must not fetch or seed v1 under the git-refs primary backend")
}

// TestResolvePushSettings_SkipsMetadataFetchUnderGitRefsPrimary pins that the
// pre-push path does not fetch the v1 metadata branch under the git-refs primary
// backend. fetchMetadataBranchIfMissing is written as a one-time cost that stops
// once the branch exists locally, but git-refs pushes per-checkpoint refs and
// never creates v1 locally — so without this gate the "one-time" fetch would run
// on every single `git push`.
func TestResolvePushSettings_SkipsMetadataFetchUnderGitRefsPrimary(t *testing.T) {
	ctx := context.Background()

	remoteDir := checkpointRemoteWithV1(t)
	localDir := gitRefsPrimaryLocalRepo(t, remoteDir)

	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()

	ps := resolvePushSettings(ctx, "origin")

	// The checkpoint URL still resolves — only the eager fetch is suppressed.
	assert.True(t, ps.hasCheckpointURL(), "checkpoint_remote should still resolve under git-refs")
	assert.Equal(t, "git@github.com:org/checkpoints.git", ps.pushTarget())

	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	defer repo.Close()

	_, err = repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.ErrorIs(t, err, plumbing.ErrReferenceNotFound,
		"resolvePushSettings must not fetch v1 under the git-refs primary backend")
}

// checkpointRemoteGitOutput runs a git command in dir and returns trimmed stdout.
func checkpointRemoteGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(testutil.RunGit(t, dir, args...))
}

// TestEnsurePrimaryRef_BootstrapLandsReadableBranch pins that after the
// enable-time bootstrap, the branch it landed is actually readable — not just
// present as a ref.
//
// A blob-filtered bootstrap looks safe (the bootstrap itself only needs the ref
// to stop a later orphan diverging) and is not. The bootstrap is only ever
// reached under the git-branch primary, where the branch it lands IS the repo's
// checkpoint store: GitStore.List reads each checkpoint's metadata.json through
// a plain tree with no blob fetcher, and the read path's recovery tier is keyed
// on the ref being missing — so once the filtered fetch lands the ref, nothing
// ever backfills the blobs and `checkpoint list` shows bare IDs forever.
//
// Asserting on the blob rather than on fetch flags is deliberate: it pins the
// property that matters (the store is readable) rather than the mechanism.
func TestEnsurePrimaryRef_BootstrapLandsReadableBranch(t *testing.T) {
	ctx := context.Background()

	remoteDir := checkpointRemoteWithV1(t)
	// --filter is only honored over the smart protocol with allowFilter set
	// server-side; the redirect below already makes this a file:// URL.
	runCheckpointRemoteGit(t, remoteDir, "config", "uploadpack.allowFilter", "true")

	remoteTip := checkpointRemoteRevParse(t, remoteDir, paths.MetadataBranchName)
	metadataBlob := checkpointRemoteRevParse(t, remoteDir,
		"refs/heads/"+paths.MetadataBranchName+":aa/aaaaaaaaaa/"+paths.MetadataFileName)

	// git-branch primary (no checkpoints block) so the bootstrap actually runs.
	localDir := checkpointRemoteLocalRepo(t, remoteDir,
		`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}, "filtered_fetches": true}}`)

	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()

	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	defer repo.Close()

	require.NoError(t, EnsurePrimaryRef(WithCheckpointRemoteBootstrap(ctx), repo))

	// The bootstrap still did its job: the local ref tracks the remote tip, so
	// no divergent orphan can be created on top of it.
	assert.Equal(t, remoteTip, checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName),
		"bootstrap must still land the local ref at the checkpoint remote's tip")

	// ...and the checkpoint's metadata blob came with it. rev-list --missing=print
	// reports absent objects with a "?" prefix without triggering the lazy fetch
	// that `git cat-file` would, so this distinguishes "present" from "promised".
	missing := checkpointRemoteGitOutput(t, localDir,
		"rev-list", "--objects", "--missing=print", "refs/heads/"+paths.MetadataBranchName)
	assert.NotContains(t, missing, "?"+metadataBlob,
		"bootstrap must land a readable branch: without metadata.json, checkpoint list shows a bare ID with no prompt, date, or counts")
}

// TestFetchBranchIfMissing_ReportsUnreachableRemote pins that a checkpoint remote
// we could not talk to is reported to the caller rather than swallowed. It used
// to return nil on every fetch failure, which made an unreachable, timing-out, or
// auth-refusing remote indistinguishable from one that was never contacted — so
// resolvePushSettings' warning could never fire and the failure left no trace.
//
// Contrast TestFetchBranchIfMissing_NoOpWhenBranchNotOnRemote: a reachable remote
// that simply lacks the branch is still a quiet no-op.
func TestFetchBranchIfMissing_ReportsUnreachableRemote(t *testing.T) {
	ctx := context.Background()

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")

	t.Chdir(localDir)

	// A path that is not a git repository at all: git fails to connect rather
	// than reporting the ref as absent.
	err := fetchMetadataBranchIfMissing(ctx, filepath.Join(t.TempDir(), "nonexistent"))
	require.Error(t, err, "an unreachable checkpoint remote must surface to the caller")

	// The branch must still not exist locally — reporting the failure does not
	// change the fail-soft outcome, only its visibility.
	assert.False(t, testutil.BranchExists(t, localDir, paths.MetadataBranchName))
}

// TestEnsurePrimaryRef_SkipsEmptyOrphanHealUnderGitRefsPrimary pins the third
// checkpoint-remote fetch path against the same rule as the other two.
//
// healPrimaryFromCheckpointRemote runs whenever a local v1 ref already exists and
// carries no data — the shape a repo enabled before the git-refs switch is left
// in. It was the one fetch path not gated on the backend, so `entire enable` on
// such a repo still pulled the whole transcript archive, on the raised foreground
// budget, for a branch git-refs never writes.
//
// Reads are unaffected: a data-free branch is treated as a miss by the read path,
// which recovers it on demand (checkpoint.TestGetSessionsBranchTree_RecoversFromDataFreeOrphan).
func TestEnsurePrimaryRef_SkipsEmptyOrphanHealUnderGitRefsPrimary(t *testing.T) {
	ctx := context.Background()

	remoteDir := checkpointRemoteWithV1(t)
	localDir := gitRefsPrimaryLocalRepo(t, remoteDir)

	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()

	// Stand up the data-free orphan the heal exists to replace.
	workBranch := checkpointRemoteCurrentBranch(t, localDir)
	runCheckpointRemoteGit(t, localDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, localDir, "rm", "-rf", ".")
	runCheckpointRemoteGit(t, localDir, "commit", "--allow-empty", "-m", "init orphan")
	orphanTip := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)
	runCheckpointRemoteGit(t, localDir, "checkout", workBranch)

	repo, err := OpenRepository(ctx)
	require.NoError(t, err)
	defer repo.Close()

	require.NoError(t, EnsurePrimaryRef(WithCheckpointRemoteBootstrap(ctx), repo))

	// The redirect would have served the branch, so an unchanged tip proves the
	// heal fetch was skipped rather than attempted and failed.
	assert.Equal(t, orphanTip, checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName),
		"enable must not heal the v1 orphan from the checkpoint remote under git-refs primary")
}

// The fetch lock only saves bandwidth for concurrent fetches; failing to take it
// must not cost the user the fetch itself.
//
// Not parallel: uses t.Chdir()
func TestFetchMetadataBranch_ProceedsWhenFetchLockUnavailable(t *testing.T) {
	ctx := context.Background()

	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	testutil.RunGit(t, remoteDir, "branch", "entire/checkpoints/v1")

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	// A directory where the lock file belongs makes every lock attempt fail.
	require.NoError(t, os.MkdirAll(filepath.Join(localDir, ".git", checkpointRemoteFetchLockName), 0o750))

	t.Chdir(localDir)

	require.NoError(t, FetchMetadataBranch(ctx, remoteDir))
	assert.True(t, testutil.BranchExists(t, localDir, "entire/checkpoints/v1"))
}

func TestBoundFetch(t *testing.T) {
	t.Parallel()

	// A fixed per-fetch deadline here is the bug this mode exists to prevent:
	// the archive outgrows it, the partial transfer is discarded, and every
	// later command restarts the same fetch from zero. The only bound is the
	// caller's overall budget from startForegroundFetch.
	t.Run("foreground adds no deadline and aborts stalls instead", func(t *testing.T) {
		t.Parallel()
		var opts remote.FetchOptions
		ctx, cancel := boundFetch(context.Background(), foregroundFetch, &opts)
		defer cancel()
		_, hasDeadline := ctx.Deadline()
		assert.False(t, hasDeadline)
		assert.True(t, opts.AbortStalled)
	})

	t.Run("hot path keeps its deadline", func(t *testing.T) {
		t.Parallel()
		var opts remote.FetchOptions
		ctx, cancel := boundFetch(context.Background(), hotPathFetch, &opts)
		defer cancel()
		deadline, hasDeadline := ctx.Deadline()
		require.True(t, hasDeadline)
		assert.WithinDuration(t, time.Now().Add(checkpointRemoteFetchTimeout), deadline, 5*time.Second)
		assert.False(t, opts.AbortStalled)
	})
}

// Concurrent commands must not each transfer the archive: a foreground fetch
// waits for one already running in the same repository, and lands nothing
// until it has the lock.
//
// Not parallel: uses t.Chdir()
func TestFetchMetadataBranch_WaitsForConcurrentFetch(t *testing.T) {
	ctx := context.Background()

	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	testutil.RunGit(t, remoteDir, "branch", "entire/checkpoints/v1")

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	t.Chdir(localDir)

	root, err := gitdir.Open(ctx)
	require.NoError(t, err)
	release, err := flock.AcquireIn(root, checkpointRemoteFetchLockName)
	require.NoError(t, err)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	done := make(chan error, 1)
	go func() { done <- FetchMetadataBranch(ctx, remoteDir) }()

	select {
	case err := <-done:
		t.Fatalf("fetch finished while another fetch held the lock (err: %v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	assert.False(t, testutil.BranchExists(t, localDir, "entire/checkpoints/v1"), "nothing may land while another fetch holds the lock")

	release()
	released = true
	require.NoError(t, <-done)
	assert.True(t, testutil.BranchExists(t, localDir, "entire/checkpoints/v1"))
}

// The push hot path does not take the fetch lock, so it must not use the tmp
// ref a lock-holding foreground fetch is writing: its promote would remove that
// ref and fail the other fetch's ref update.
//
// Not parallel: uses t.Chdir()
func TestFetchBranchIfMissing_LeavesForegroundTmpRefAlone(t *testing.T) {
	ctx := context.Background()

	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "remote")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "remote")
	testutil.RunGit(t, remoteDir, "branch", "entire/checkpoints/v1")

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "local")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "local")
	t.Chdir(localDir)

	root, err := gitdir.Open(ctx)
	require.NoError(t, err)
	release, err := flock.AcquireIn(root, checkpointRemoteFetchLockName)
	require.NoError(t, err)
	defer release()

	foregroundTmpRef := FetchTmpRefPrefix + "entire/checkpoints/v1"
	inFlight := strings.TrimSpace(testutil.RunGit(t, localDir, "rev-parse", "HEAD"))
	testutil.RunGit(t, localDir, "update-ref", foregroundTmpRef, inFlight)

	require.NoError(t, fetchMetadataBranchIfMissing(ctx, remoteDir))

	assert.True(t, testutil.BranchExists(t, localDir, "entire/checkpoints/v1"))
	assert.Equal(t, inFlight, strings.TrimSpace(testutil.RunGit(t, localDir, "rev-parse", foregroundTmpRef)),
		"the hot path must not overwrite or remove the foreground fetch's tmp ref")
}

// A command waiting behind another fetch must stop on Ctrl-C rather than wait
// out the other fetch, and must not then fetch on the cancelled context.
//
// Not parallel: uses t.Chdir()
func TestFetchMetadataBranch_CancelWhileWaitingForFetchLock(t *testing.T) {
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	testutil.RunGit(t, remoteDir, "branch", "entire/checkpoints/v1")

	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	t.Chdir(localDir)

	root, err := gitdir.Open(context.Background())
	require.NoError(t, err)
	release, err := flock.AcquireIn(root, checkpointRemoteFetchLockName)
	require.NoError(t, err)
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- FetchMetadataBranch(ctx, remoteDir) }()

	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("fetch kept waiting for the lock after its context was cancelled")
	}
	assert.False(t, testutil.BranchExists(t, localDir, "entire/checkpoints/v1"), "a cancelled waiter must not fetch")
}

func TestParseForegroundFetchBudget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset uses the default", value: "", want: defaultForegroundFetchBudget},
		{name: "duration", value: "45m", want: 45 * time.Minute},
		{name: "surrounding space", value: " 2h ", want: 2 * time.Hour},
		{name: "not a duration", value: "30", want: defaultForegroundFetchBudget, wantErr: true},
		{name: "zero", value: "0s", want: defaultForegroundFetchBudget, wantErr: true},
		{name: "negative", value: "-5m", want: defaultForegroundFetchBudget, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseForegroundFetchBudget(tt.value)
			assert.Equal(t, tt.want, got)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// A waiter whose budget runs out must give up, not fetch unserialized: parallel
// callers that each fall back to their own transfer move the archive N times.
//
// Not parallel: uses t.Chdir() and t.Setenv()
func TestFetchMetadataBranch_BudgetExpiresWhileWaitingForFetchLock(t *testing.T) {
	t.Setenv(foregroundFetchBudgetEnvVar, "300ms")
	remoteDir, localDir := setupCheckpointFetchRepos(t)
	t.Chdir(localDir)

	root, err := gitdir.Open(context.Background())
	require.NoError(t, err)
	release, err := flock.AcquireIn(root, checkpointRemoteFetchLockName)
	require.NoError(t, err)
	defer release()

	done := make(chan error, 1)
	go func() { done <- FetchMetadataBranch(context.Background(), remoteDir) }()

	select {
	case err := <-done:
		require.ErrorIs(t, err, errForegroundFetchBudget)
		assert.Contains(t, err.Error(), foregroundFetchBudgetEnvVar, "the error must name the setting that raises the budget")
	case <-time.After(5 * time.Second):
		t.Fatal("fetch kept waiting for the lock after its budget ran out")
	}
	assert.False(t, testutil.BranchExists(t, localDir, "entire/checkpoints/v1"), "a waiter out of budget must not fetch")
}

// The budget covers the transfer too: a server that accepts the connection and
// never answers prints nothing, so only the budget ends the fetch before the
// stall window does.
//
// Not parallel: uses t.Chdir() and t.Setenv()
func TestFetchMetadataBranch_BudgetBoundsTheFetch(t *testing.T) {
	t.Setenv(foregroundFetchBudgetEnvVar, "1s")
	t.Setenv(remote.CheckpointTokenEnvVar, "")
	_, localDir := setupCheckpointFetchRepos(t)
	t.Chdir(localDir)
	url, _ := silentHTTPRemote(t)

	done := make(chan error, 1)
	go func() { done <- FetchMetadataBranch(context.Background(), url) }()

	select {
	case err := <-done:
		require.ErrorIs(t, err, errForegroundFetchBudget)
		assert.Contains(t, err.Error(), foregroundFetchBudgetEnvVar)
	case <-time.After(30 * time.Second):
		t.Fatal("fetch outlived its budget")
	}
}

// A remote that stalls costs each command that tries it a full stall window.
// Right after one slow failure, the next foreground fetch from the same remote
// fails fast without contacting it.
//
// Not parallel: uses t.Chdir() and t.Setenv()
func TestFetchMetadataBranch_FailsFastAfterSlowFailure(t *testing.T) {
	// Long enough for git to start and connect on a loaded machine; a shorter
	// budget can run out first, and then the remote is never contacted at all.
	const budget = 5 * time.Second
	t.Setenv(foregroundFetchBudgetEnvVar, budget.String())
	t.Setenv(remote.CheckpointTokenEnvVar, "")
	_, localDir := setupCheckpointFetchRepos(t)
	t.Chdir(localDir)
	url, conns := silentHTTPRemote(t)

	require.ErrorIs(t, FetchMetadataBranch(context.Background(), url), errForegroundFetchBudget)
	// The server counts a connection in its own goroutine, possibly after the
	// fetch has already returned.
	require.Eventually(t, func() bool { return conns.Load() > 0 }, 5*time.Second, 10*time.Millisecond,
		"the first fetch must reach the remote")
	dialed := conns.Load()

	start := time.Now()
	err := FetchMetadataBranch(context.Background(), url)
	require.ErrorIs(t, err, errRecentSlowFetchFailure)
	assert.Less(t, time.Since(start), budget, "a fail-fast fetch must not wait out the budget")
	assert.Equal(t, dialed, conns.Load(), "a fail-fast fetch must not contact the remote")
}

// Commands queued on the fetch lock behind a fetch that stalls must fail
// together when it does, not each pay the stall window in turn.
//
// Not parallel: uses t.Chdir() and t.Setenv()
func TestFetchMetadataBranch_WaiterFailsFastWhenHolderStalls(t *testing.T) {
	t.Setenv(remote.CheckpointTokenEnvVar, "")
	_, localDir := setupCheckpointFetchRepos(t)
	t.Chdir(localDir)
	url, conns := silentHTTPRemote(t)
	ctx := context.Background()

	root, err := gitdir.Open(ctx)
	require.NoError(t, err)
	release, err := flock.AcquireIn(root, checkpointRemoteFetchLockName)
	require.NoError(t, err)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	done := make(chan error, 1)
	go func() { done <- FetchMetadataBranch(ctx, url) }()
	time.Sleep(200 * time.Millisecond)

	recordForegroundFetchOutcome(ctx, "", url, "refs/heads/"+paths.MetadataBranchName,
		fmt.Errorf("git fetch: %w: no progress for 10m0s", remote.ErrFetchStalled))
	release()
	released = true

	select {
	case err := <-done:
		require.ErrorIs(t, err, errRecentSlowFetchFailure)
		assert.Contains(t, err.Error(), remote.ErrFetchStalled.Error(), "the error must say why the earlier fetch failed")
	case <-time.After(5 * time.Second):
		t.Fatal("waiter fetched again after the lock holder stalled")
	}
	assert.Zero(t, conns.Load(), "the waiter must not contact the remote")
}

// The fail-fast is scoped to the remote that failed, expires, and only follows
// slow failures: a fast failure such as a missing repository costs little to
// retry, and blocking the retry would hide the fix.
//
// Not parallel: uses t.Chdir()
func TestFetchMetadataBranch_SlowFailureScope(t *testing.T) {
	srcRef := "refs/heads/" + paths.MetadataBranchName
	stalled := fmt.Errorf("git fetch: %w", remote.ErrFetchStalled)

	t.Run("another remote still fetches", func(t *testing.T) {
		remoteDir, localDir := setupCheckpointFetchRepos(t)
		t.Chdir(localDir)
		ctx := context.Background()
		recordForegroundFetchOutcome(ctx, "", "https://example.invalid/other.git", srcRef, stalled)

		require.NoError(t, FetchMetadataBranch(ctx, remoteDir))
		assert.True(t, testutil.BranchExists(t, localDir, paths.MetadataBranchName))
	})

	t.Run("an expired failure is retried and a success clears it", func(t *testing.T) {
		remoteDir, localDir := setupCheckpointFetchRepos(t)
		t.Chdir(localDir)
		ctx := context.Background()
		root, err := gitdir.Open(ctx)
		require.NoError(t, err)
		require.NoError(t, writeSlowFetchFailure(root, slowFetchFailure{
			Remote: remote.RedactURL(remoteDir),
			Ref:    srcRef,
			Reason: remote.ErrFetchStalled.Error(),
			At:     time.Now().Add(-recentSlowFetchFailureWindow - time.Second),
		}))

		require.NoError(t, FetchMetadataBranch(ctx, remoteDir))
		_, err = root.Stat(checkpointRemoteFetchFailureName)
		assert.ErrorIs(t, err, os.ErrNotExist, "a successful fetch must clear the recorded failure")
	})

	t.Run("a fast failure is not recorded", func(t *testing.T) {
		_, localDir := setupCheckpointFetchRepos(t)
		t.Chdir(localDir)
		missing := filepath.Join(t.TempDir(), "missing.git")

		require.Error(t, FetchMetadataBranch(context.Background(), missing))
		err := FetchMetadataBranch(context.Background(), missing)
		require.Error(t, err)
		assert.NotErrorIs(t, err, errRecentSlowFetchFailure)
	})
}

// A caller that opted in answers from a fetch that finished within the window,
// its success and its failure alike; every other caller, and an expired
// record, fetches again.
//
// Not parallel: uses t.Chdir()
func TestFetchMetadataBranch_RecentFetchReuse(t *testing.T) {
	srcRef := "refs/heads/" + paths.MetadataBranchName

	t.Run("a success is reused without contacting the remote", func(t *testing.T) {
		remoteDir, localDir := setupCheckpointFetchRepos(t)
		t.Chdir(localDir)
		ctx := WithRecentFetchReuse(context.Background())
		require.NoError(t, FetchMetadataBranch(ctx, remoteDir))

		gone := remoteDir + ".gone"
		require.NoError(t, os.Rename(remoteDir, gone))
		require.NoError(t, FetchMetadataBranch(ctx, remoteDir), "the fetch that just worked must be reused")
		require.Error(t, FetchMetadataBranch(context.Background(), remoteDir),
			"a caller that did not opt in must fetch, and so see the remote is gone")
	})

	t.Run("another process's failure is reused", func(t *testing.T) {
		remoteDir, localDir := setupCheckpointFetchRepos(t)
		t.Chdir(localDir)
		ctx := WithRecentFetchReuse(context.Background())
		root, err := gitdir.Open(ctx)
		require.NoError(t, err)
		require.NoError(t, writeFetchRecord(root, checkpointRemoteRecentFetchName, recentFetch{
			Remote: remote.RedactURL(remoteDir),
			Ref:    srcRef,
			OK:     false,
			PID:    os.Getpid() + 1,
			At:     time.Now(),
		}))

		require.ErrorIs(t, FetchMetadataBranch(ctx, remoteDir), errRecentFetchFailed)
	})

	t.Run("this process retries its own failure", func(t *testing.T) {
		remoteDir, localDir := setupCheckpointFetchRepos(t)
		t.Chdir(localDir)
		ctx := WithRecentFetchReuse(context.Background())
		gone := remoteDir + ".gone"
		require.NoError(t, os.Rename(remoteDir, gone))
		err := FetchMetadataBranch(ctx, remoteDir)
		require.Error(t, err)
		require.NotErrorIs(t, err, errRecentFetchFailed)

		require.NoError(t, os.Rename(gone, remoteDir))
		require.NoError(t, FetchMetadataBranch(ctx, remoteDir),
			"a transient failure must not make the same command's fallback report a miss")
	})

	t.Run("an expired outcome fetches again", func(t *testing.T) {
		remoteDir, localDir := setupCheckpointFetchRepos(t)
		t.Chdir(localDir)
		ctx := WithRecentFetchReuse(context.Background())
		root, err := gitdir.Open(ctx)
		require.NoError(t, err)
		require.NoError(t, writeFetchRecord(root, checkpointRemoteRecentFetchName, recentFetch{
			Remote: remote.RedactURL(remoteDir),
			Ref:    srcRef,
			OK:     false,
			At:     time.Now().Add(-recentFetchReuseWindow - time.Second),
		}))

		require.NoError(t, FetchMetadataBranch(ctx, remoteDir))
		assert.True(t, testutil.BranchExists(t, localDir, paths.MetadataBranchName))
	})

	t.Run("another remote's outcome is not reused", func(t *testing.T) {
		remoteDir, localDir := setupCheckpointFetchRepos(t)
		t.Chdir(localDir)
		ctx := WithRecentFetchReuse(context.Background())
		root, err := gitdir.Open(ctx)
		require.NoError(t, err)
		require.NoError(t, writeFetchRecord(root, checkpointRemoteRecentFetchName, recentFetch{
			Remote: "https://example.invalid/other.git",
			Ref:    srcRef,
			OK:     false,
			At:     time.Now(),
		}))

		require.NoError(t, FetchMetadataBranch(ctx, remoteDir))
	})

	t.Run("an outcome dated in the future is not reused", func(t *testing.T) {
		remoteDir, localDir := setupCheckpointFetchRepos(t)
		t.Chdir(localDir)
		ctx := WithRecentFetchReuse(context.Background())
		root, err := gitdir.Open(ctx)
		require.NoError(t, err)
		require.NoError(t, writeFetchRecord(root, checkpointRemoteRecentFetchName, recentFetch{
			Remote: remote.RedactURL(remoteDir),
			Ref:    srcRef,
			OK:     false,
			PID:    os.Getpid() + 1,
			At:     time.Now().Add(time.Hour),
		}))

		require.NoError(t, FetchMetadataBranch(ctx, remoteDir))
	})

	t.Run("a fetch cut short leaves no outcome", func(t *testing.T) {
		t.Setenv(foregroundFetchBudgetEnvVar, "1s")
		t.Setenv(remote.CheckpointTokenEnvVar, "")
		_, localDir := setupCheckpointFetchRepos(t)
		t.Chdir(localDir)
		url, _ := silentHTTPRemote(t)
		ctx := WithRecentFetchReuse(context.Background())

		require.ErrorIs(t, FetchMetadataBranch(ctx, url), errForegroundFetchBudget)
		assert.False(t, readFetchRecord(ctx, "", checkpointRemoteRecentFetchName, &recentFetch{}),
			"a fetch that ran out of budget says nothing about the remote")

		require.ErrorIs(t, FetchMetadataBranch(ctx, url), errRecentSlowFetchFailure)
		assert.False(t, readFetchRecord(ctx, "", checkpointRemoteRecentFetchName, &recentFetch{}),
			"a fetch refused by the slow-failure record says nothing about the remote")
	})
}

// silentHTTPRemote returns the URL of a server that accepts connections and
// never answers, and a count of the connections it accepted.
func silentHTTPRemote(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	conns := &atomic.Int32{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	return "http://" + ln.Addr().String() + "/repo.git", conns
}

// setupCheckpointFetchRepos returns a remote with a checkpoint branch and a
// local repository without one.
func setupCheckpointFetchRepos(t *testing.T) (remoteDir, localDir string) {
	t.Helper()
	remoteDir = t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	testutil.RunGit(t, remoteDir, "branch", "entire/checkpoints/v1")

	localDir = t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	return remoteDir, localDir
}

// An empty-orphan heal is best-effort: running out of budget while another
// fetch holds the lock must leave `entire enable` working on the local orphan.
//
// Not parallel: uses t.Chdir() and t.Setenv()
func TestEnsurePrimaryRef_HealLockWaitFailureKeepsOrphan(t *testing.T) {
	t.Setenv(foregroundFetchBudgetEnvVar, "300ms")
	localDir, _ := setupEmptyOrphanHeal(t)
	orphanTip := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)

	root, err := gitdir.Open(context.Background())
	require.NoError(t, err)
	release, err := flock.AcquireIn(root, checkpointRemoteFetchLockName)
	require.NoError(t, err)
	defer release()

	repo, err := OpenRepository(context.Background())
	require.NoError(t, err)
	defer repo.Close()

	require.NoError(t, EnsurePrimaryRef(WithCheckpointRemoteBootstrap(context.Background()), repo))
	assert.Equal(t, orphanTip, checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName))
}

// A checkpoint written to the local orphan while the heal waits for the fetch
// lock must survive: the heal force-sets the ref, so it has to re-check for
// data once it holds the lock.
//
// Not parallel: uses t.Chdir()
func TestEnsurePrimaryRef_HealKeepsCheckpointWrittenWhileWaitingForLock(t *testing.T) {
	localDir, remoteTip := setupEmptyOrphanHeal(t)

	root, err := gitdir.Open(context.Background())
	require.NoError(t, err)
	release, err := flock.AcquireIn(root, checkpointRemoteFetchLockName)
	require.NoError(t, err)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	repo, err := OpenRepository(context.Background())
	require.NoError(t, err)
	defer repo.Close()

	done := make(chan error, 1)
	go func() { done <- EnsurePrimaryRef(WithCheckpointRemoteBootstrap(context.Background()), repo) }()

	// Write the checkpoint through a second worktree so the main worktree, which
	// the waiting heal resolved, stays untouched.
	metadataWorktree := filepath.Join(t.TempDir(), "metadata")
	testutil.RunGit(t, localDir, "worktree", "add", metadataWorktree, paths.MetadataBranchName)
	commitCheckpointRemoteMetadata(t, metadataWorktree, "bbbbbbbbbbbb", "device-b")
	localCheckpoint := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)

	release()
	released = true
	require.NoError(t, <-done)

	localTip := checkpointRemoteRevParse(t, localDir, paths.MetadataBranchName)
	assert.NotEqual(t, remoteTip, localTip, "the heal must not replace a branch that gained data")
	assert.Equal(t, localCheckpoint, localTip)
}

// setupEmptyOrphanHeal returns a local repository, now the working directory,
// whose metadata branch is an empty orphan and whose checkpoint_remote holds a
// real checkpoint at remoteTip.
func setupEmptyOrphanHeal(t *testing.T) (localDir, remoteTip string) {
	t.Helper()
	remoteDir := t.TempDir()
	testutil.InitRepo(t, remoteDir)
	testutil.WriteFile(t, remoteDir, "f.txt", "init")
	testutil.GitAdd(t, remoteDir, "f.txt")
	testutil.GitCommit(t, remoteDir, "init")
	remoteDefaultBranch := checkpointRemoteCurrentBranch(t, remoteDir)
	runCheckpointRemoteGit(t, remoteDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, remoteDir, "rm", "-rf", ".")
	commitCheckpointRemoteMetadata(t, remoteDir, "aaaaaaaaaaaa", "device-a")
	runCheckpointRemoteGit(t, remoteDir, "checkout", remoteDefaultBranch)
	remoteTip = checkpointRemoteRevParse(t, remoteDir, paths.MetadataBranchName)

	localDir = t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "f.txt", "init")
	testutil.GitAdd(t, localDir, "f.txt")
	testutil.GitCommit(t, localDir, "init")
	runCheckpointRemoteGit(t, localDir, "remote", "add", "origin", "git@github.com:org/main-repo.git")
	runCheckpointRemoteGit(t, localDir, "checkout", "--orphan", paths.MetadataBranchName)
	runCheckpointRemoteGit(t, localDir, "rm", "-rf", ".")
	runCheckpointRemoteGit(t, localDir, "commit", "--allow-empty", "-m", "Initialize metadata ref")
	runCheckpointRemoteGit(t, localDir, "checkout", remoteDefaultBranch)

	entireDir := filepath.Join(localDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(entireDir, "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`),
		0o644,
	))
	redirectGitURL(t, localDir, "git@github.com:org/checkpoints.git", "file://"+remoteDir)

	t.Chdir(localDir)
	paths.ClearWorktreeRootCache()
	return localDir, remoteTip
}

// Not parallel: uses t.Chdir()
func TestFetchMetadataBranch_DeepFetchesWhenShallowHistoryHidesTheMergeBase(t *testing.T) {
	cloneDir := cloneWithShallowHiddenMergeBase(t)
	bareDir := strings.TrimSpace(testutil.RunGit(t, cloneDir, "remote", "get-url", "origin"))
	t.Chdir(cloneDir)
	paths.ClearWorktreeRootCache()
	ref := metadataLocalRef()

	require.NoError(t, FetchMetadataBranch(t.Context(), bareDir))

	assert.Equal(t,
		strings.TrimSpace(testutil.RunGit(t, cloneDir, "rev-parse", metadataOriginRemoteRef().String())),
		strings.TrimSpace(testutil.RunGit(t, cloneDir, "rev-parse", ref.String())),
		"the deep fetch reveals the merge base, so the local ref fast-forwards to the teammate's update")
}

// Not parallel: uses t.Chdir()
//
// An Entire-native checkpoint store takes only refs/entire/checkpoints/*
// refs: on the git-branch backend the v1 branch is never pushed or fetched
// there, and checkpoints stay local until the clone switches to git-refs.
func TestResolvePushSettings_EntireStoreNeedsGitRefs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		checkpoints string
		withheld    bool
	}{
		{name: "default git-branch", checkpoints: "", withheld: true},
		{name: "explicit git-branch", checkpoints: `, "checkpoints": {"primary": {"type": "git-branch"}}`, withheld: true},
		{name: "git-refs", checkpoints: `, "checkpoints": {"primary": {"type": "git-refs"}}`, withheld: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localDir := t.TempDir()
			testutil.InitRepo(t, localDir)
			testutil.WriteFile(t, localDir, "f.txt", "init")
			testutil.GitAdd(t, localDir, "f.txt")
			testutil.GitCommit(t, localDir, "init")
			testutil.RunGit(t, localDir, "remote", "add", "origin", "entire://app.entire.io/et/org/main-repo")

			entireDir := filepath.Join(localDir, ".entire")
			require.NoError(t, os.MkdirAll(entireDir, 0o755))
			require.NoError(t, os.WriteFile(
				filepath.Join(entireDir, "settings.json"),
				[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "entire", "repo": "org/checkpoints"}}`+tc.checkpoints+`}`),
				0o644,
			))
			t.Chdir(localDir)

			ps := resolvePushSettings(context.Background(), "origin")
			if tc.withheld {
				require.Error(t, ps.withheld)
				assert.Contains(t, ps.withheld.Error(), "takes only the git-refs checkpoint backend")
				assert.False(t, ps.hasCheckpointURL(), "the v1 branch must not go to an Entire checkpoint repository")
				return
			}
			require.NoError(t, ps.withheld)
			assert.Equal(t, "entire://app.entire.io/et/org/checkpoints", ps.pushTarget())
		})
	}
}

// Not parallel: uses t.Chdir()
//
// The enable bootstrap and empty-orphan heal fetch the v1 branch, which an
// Entire checkpoint repository never holds: no fetch URL is resolved for one.
func TestResolveCheckpointFetchURL_EntireStoreHasNoV1(t *testing.T) {
	localDir := t.TempDir()
	testutil.InitRepo(t, localDir)
	testutil.RunGit(t, localDir, "remote", "add", "origin", "entire://app.entire.io/et/org/main-repo")
	require.NoError(t, os.MkdirAll(filepath.Join(localDir, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, ".entire", "settings.json"),
		[]byte(`{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "entire", "repo": "org/checkpoints"}}}`), 0o644))
	t.Chdir(localDir)

	url, ok := resolveCheckpointFetchURL(context.Background(), localDir)
	assert.False(t, ok)
	assert.Empty(t, url)
}
