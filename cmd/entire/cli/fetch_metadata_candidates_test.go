package cli

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// When both remotes contain metadata, they point at different commits so tests
// can identify which candidate served the fetch.
func metadataCandidatesFixture(t *testing.T, onOrigin, onUpstream bool) (localDir, originHash, upstreamHash string) {
	t.Helper()
	testutil.IsolateGitConfigEnv(t)

	tmpDir := t.TempDir()
	originBare := filepath.Join(tmpDir, "origin.git")
	upstreamBare := filepath.Join(tmpDir, "upstream.git")
	localDir = filepath.Join(tmpDir, "local")
	runGit(t, tmpDir, "init", "--bare", originBare)
	runGit(t, tmpDir, "init", "--bare", upstreamBare)

	testutil.InitRepo(t, localDir)
	testutil.WriteFile(t, localDir, "README.md", "hello")
	testutil.GitAdd(t, localDir, "README.md")
	testutil.GitCommit(t, localDir, "init")
	runGit(t, localDir, "remote", "add", "origin", originBare)
	runGit(t, localDir, "remote", "add", "upstream", upstreamBare)

	// Metadata branch at commit A.
	runGit(t, localDir, "branch", paths.MetadataBranchName)
	if onOrigin {
		// Commit A → origin (the legacy tier's copy).
		runGit(t, localDir, "push", "--quiet", "origin", paths.MetadataBranchName)
		originHash = revParse(t, localDir, paths.MetadataBranchName)
	}

	if onUpstream {
		if onOrigin {
			// Advance to commit B so the elected remote's tip differs from
			// origin's.
			runGit(t, localDir, "checkout", "--quiet", paths.MetadataBranchName)
			testutil.WriteFile(t, localDir, "metadata-b.txt", "checkpoint B")
			testutil.GitAdd(t, localDir, "metadata-b.txt")
			testutil.GitCommit(t, localDir, "checkpoint B")
			runGit(t, localDir, "checkout", "--quiet", "-")
		}
		runGit(t, localDir, "push", "--quiet", "upstream", paths.MetadataBranchName)
		upstreamHash = revParse(t, localDir, paths.MetadataBranchName)
	}

	// Drop local metadata state so the fetch decides what gets created.
	// Tracking refs may or may not exist depending on git's push behavior, so
	// their deletion is best-effort.
	runGit(t, localDir, "branch", "-D", paths.MetadataBranchName)
	for _, ref := range []string{
		"refs/remotes/origin/" + paths.MetadataBranchName,
		"refs/remotes/upstream/" + paths.MetadataBranchName,
	} {
		cmd := exec.CommandContext(t.Context(), "git", "-C", localDir, "update-ref", "-d", ref)
		cmd.Env = testutil.GitIsolatedEnv()
		_ = cmd.Run() //nolint:errcheck // best-effort cleanup of maybe-missing tracking refs
	}

	testutil.WriteCheckpointPushRemoteSetting(t, localDir, "upstream")
	t.Chdir(localDir)
	return localDir, originHash, upstreamHash
}

func refExists(t *testing.T, dir, ref string) bool {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "-C", dir, "rev-parse", "--verify", "--quiet", ref)
	cmd.Env = testutil.GitIsolatedEnv()
	return cmd.Run() == nil
}

// A legacy-tier read must not advance the local primary (#1374 confinement).
func TestFetchMetadataTreeOnly_LegacyOriginFetchNeverAdvancesLocal(t *testing.T) {
	localDir, originHash, _ := metadataCandidatesFixture(t, true, false)

	require.NoError(t, FetchMetadataTreeOnly(context.Background()))

	assert.False(t, refExists(t, localDir, "refs/heads/"+paths.MetadataBranchName),
		"a legacy-tier fetch must never create the local metadata branch")
	require.True(t, refExists(t, localDir, "refs/remotes/origin/"+paths.MetadataBranchName),
		"the legacy-tier fetch must land in origin's tracking ref")
	assert.Equal(t, originHash, revParse(t, localDir, "refs/remotes/origin/"+paths.MetadataBranchName))
}

func TestFetchMetadataTreeOnly_ElectedCandidateWinsAndAdvancesLocal(t *testing.T) {
	localDir, originHash, upstreamHash := metadataCandidatesFixture(t, true, true)

	require.NoError(t, FetchMetadataTreeOnly(context.Background()))

	require.True(t, refExists(t, localDir, "refs/heads/"+paths.MetadataBranchName),
		"the elected remote's fetch must create the local metadata branch")
	got := revParse(t, localDir, "refs/heads/"+paths.MetadataBranchName)
	assert.Equal(t, upstreamHash, got, "the elected candidate must win")
	assert.NotEqual(t, originHash, got)
}

// A failed candidate fetch counts as absence only when that remote answered
// without the branch. One remote that could not be read makes the outcome a
// failure, because the branch may be there.
func TestFetchMetadataTreeOnly_ClassifiesAbsenceAndFailureAcrossCandidates(t *testing.T) {
	unreadable := func(t *testing.T, localDir, remoteName string) {
		t.Helper()
		runGit(t, localDir, "remote", "set-url", remoteName, filepath.Join(t.TempDir(), "missing.git"))
	}
	tests := []struct {
		name                 string
		onOrigin, onUpstream bool
		unreadable           string
		wantErr, wantAbsent  bool
	}{
		{name: "no remote has the branch", wantErr: true, wantAbsent: true},
		{name: "elected unreadable, origin lacks the branch", unreadable: "upstream", wantErr: true},
		{name: "origin unreadable, elected lacks the branch", unreadable: "origin", wantErr: true},
		{name: "elected fetched, origin unreadable", onUpstream: true, unreadable: "origin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			localDir, _, _ := metadataCandidatesFixture(t, tt.onOrigin, tt.onUpstream)
			if tt.unreadable != "" {
				unreadable(t, localDir, tt.unreadable)
			}

			err := FetchMetadataTreeOnly(context.Background())
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tt.wantAbsent, errors.Is(err, plumbing.ErrReferenceNotFound), "err: %v", err)
		})
	}
}
