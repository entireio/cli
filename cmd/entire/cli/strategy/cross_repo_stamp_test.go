package strategy

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// A session whose latest turn started in another repository but that also
// has state here was stamped by the normal path: no marker replaces its
// condensed checkpoint.
func TestStampedCrossRepoHome_LocalSessionIsNotCrossRepo(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir.
	entireDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600))
	newRepo := func() string {
		dir := t.TempDir()
		testutil.InitRepo(t, dir)
		testutil.WriteFile(t, dir, "f.txt", "x")
		testutil.GitAdd(t, dir, "f.txt")
		testutil.GitCommit(t, dir, "init")
		return dir
	}
	home, here := newRepo(), newRepo()
	ctx := context.Background()

	t.Chdir(home)
	paths.ClearWorktreeRootCache()
	gitdir.ClearCache()
	session.ClearGitCommonDirCache()
	homeCommon, err := gitdir.CommonDir(ctx)
	require.NoError(t, err)
	store, err := session.NewStateStoreForCommonDir(homeCommon)
	require.NoError(t, err)
	require.NoError(t, store.Save(ctx, &session.State{SessionID: "sess", StartedAt: time.Now()}))
	// Owned by an ancestor of the "commit" (this process), as post-commit requires.
	require.NoError(t, writeCrossRepoPointer(crossRepoPointer{SessionID: "sess", Owner: *selfAncestorOwner(t), Worktree: home}))

	t.Chdir(here)
	paths.ClearWorktreeRootCache()
	gitdir.ClearCache()
	session.ClearGitCommonDirCache()
	assert.NotNil(t, stampedCrossRepoSource(ctx, []string{"sess"}), "homed only in the other repository")

	require.NoError(t, SaveSessionState(ctx, &SessionState{SessionID: "sess", StartedAt: time.Now()}))
	assert.Nil(t, stampedCrossRepoSource(ctx, []string{"sess"}), "state here: the normal path stamped it")
}
