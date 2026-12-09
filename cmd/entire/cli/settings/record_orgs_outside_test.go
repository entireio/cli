package settings

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// `entire enable --global --org` run outside a repository has no remotes to
// read, so the org rule must not warn about them; inside one it still may.
func TestOutsideRepository(t *testing.T) {
	outside := t.TempDir()
	t.Chdir(outside)
	paths.ClearWorktreeRootCache()
	assert.True(t, outsideRepository(t.Context()))

	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()
	assert.False(t, outsideRepository(t.Context()))
}
