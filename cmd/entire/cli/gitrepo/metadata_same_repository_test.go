package gitrepo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Two spellings of one common directory name the same repository.
func TestSameRepository(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	common := filepath.Join(base, "repo.git")
	require.NoError(t, os.Mkdir(common, 0o755))
	link := filepath.Join(base, "link.git")
	require.NoError(t, os.Symlink(common, link))
	other := filepath.Join(base, "other.git")
	require.NoError(t, os.Mkdir(other, 0o755))

	require.True(t, SameRepository(WorktreeMetadata{CommonDir: common}, WorktreeMetadata{CommonDir: link}))
	require.False(t, SameRepository(WorktreeMetadata{CommonDir: common}, WorktreeMetadata{CommonDir: other}))
}
