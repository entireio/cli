package strategy

import (
	"context"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `entire clean` and `entire doctor` act on the strict worktree-suffixed shape
// only; `entire clean --all` also lists the bare entire/<hex> form, which a
// human short-SHA branch can look like. Uses t.Chdir — do NOT add
// t.Parallel().
func TestListRemovableLegacyShadowBranches(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)

	for _, branch := range []string{"entire/1234567-abcdef", "entire/fedcba9", paths.MetadataBranchName} {
		testutil.RunGit(t, dir, "branch", branch)
	}

	removable, err := ListRemovableLegacyShadowBranches(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"entire/1234567-abcdef"}, removable)

	all, err := ListLegacyShadowBranches(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"entire/1234567-abcdef", "entire/fedcba9"}, all)
}

// Without git's ref list a user push is refused while legacy shadow branches
// exist, each cause with its own advice. A direct caller of PrePush, such as a
// checkpoint-only upload, is not a user push and passes. Uses t.Chdir — do NOT
// add t.Parallel().
func TestCheckOuterPush_NoRefListWithLegacyShadowBranch(t *testing.T) {
	dir := setupGitRepo(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	testutil.RunGit(t, dir, "branch", "entire/1234567-abcdef")

	require.NoError(t, CheckOuterPush(context.Background()), "a direct caller sends no project branches")

	for _, tt := range []struct {
		name    string
		ctx     context.Context
		want    string
		notWant string
	}{
		{"old hook line", WithPrePushRefsNotPassed(context.Background()), "entire enable", "TMPDIR"},
		{"unsaved list", WithPrePushRefsUnsaved(context.Background()), "TMPDIR", "entire enable"},
		{"unreadable list", WithPrePushRefsFrom(context.Background(), failingReader{}), "could not read", "TMPDIR"},
	} {
		err := CheckOuterPush(tt.ctx)
		require.ErrorIs(t, err, ErrOuterPushUncheckable, tt.name)
		require.ErrorContains(t, err, "entire/1234567-abcdef", tt.name)
		require.ErrorContains(t, err, tt.want, tt.name)
		require.NotContains(t, err.Error(), tt.notWant, tt.name)
	}

	testutil.RunGit(t, dir, "branch", "-D", "entire/1234567-abcdef")
	require.NoError(t, CheckOuterPush(WithPrePushRefsNotPassed(context.Background())))
}
