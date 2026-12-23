package strategy

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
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
	assert.NotNil(t, stampedCrossRepoSource(ctx, []string{"sess"}, nil), "homed only in the other repository")

	require.NoError(t, SaveSessionState(ctx, &SessionState{SessionID: "sess", StartedAt: time.Now()}))
	assert.Nil(t, stampedCrossRepoSource(ctx, []string{"sess"}, nil), "state here: the normal path stamped it")
}

// A commit whose post-commit runs after the session started another turn
// links the turn prepare stamped it in, which prepare records with the
// stamp.
func TestStampedCrossRepoSource_LinksTheStampedTurn(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir.
	entireDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	t.Setenv(userdirs.EnvDataDir, t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600))
	here := t.TempDir()
	testutil.InitRepo(t, here)
	testutil.WriteFile(t, here, "f.txt", "x")
	testutil.GitAdd(t, here, "f.txt")
	testutil.GitCommit(t, here, "init")
	t.Chdir(here)
	paths.ClearWorktreeRootCache()
	gitdir.ClearCache()
	session.ClearGitCommonDirCache()
	ctx := context.Background()

	pointers, err := openCrossRepoPointers(crossRepoHomelessDir, true)
	require.NoError(t, err)
	defer pointers.Close()
	require.NoError(t, writeCrossRepoPointerIn(pointers, crossRepoPointer{SessionID: "sess", Owner: *selfAncestorOwner(t), TurnID: "turn-a"}))
	cpID, err := id.Generate()
	require.NoError(t, err)
	require.True(t, recordStampedTrailer(withLinkedSessions(ctx, []string{"sess"}), cpID))
	recordCrossRepoTurn(ctx, cpID, "turn-a")
	// The next turn starts before post-commit.
	require.NoError(t, writeCrossRepoPointerIn(pointers, crossRepoPointer{SessionID: "sess", Owner: *selfAncestorOwner(t), TurnID: "turn-b"}))

	linked, _, turns := takeStampRecords(ctx)
	src := stampedCrossRepoSource(ctx, linked[cpID], stampedTurnFor(turns, cpID))
	require.NotNil(t, src)
	assert.Equal(t, "turn-a", src.TurnID)
}
