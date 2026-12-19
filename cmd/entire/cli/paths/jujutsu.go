package paths

import (
	"os"
	"path/filepath"
)

// JujutsuDirName is Jujutsu's metadata directory. Every jj workspace root has
// one (in a colocated repo beside .git, in a secondary `jj workspace add`
// checkout with a `repo` file pointing at the shared repository).
const JujutsuDirName = ".jj"

// IsJujutsuWorkspace reports whether worktreeRoot is the root of a Jujutsu
// workspace. It only stats .jj: nothing beneath it is read, so a repository
// cannot redirect Entire through a path inside it.
//
// jj does not run git hooks. Entire's checkpoint capture and checkpoint push
// are git hooks (post-commit, pre-push), so in a jj workspace they never fire
// and capture is manual; callers use this to say so instead of reporting a
// healthy setup that silently captures nothing.
func IsJujutsuWorkspace(worktreeRoot string) bool {
	if worktreeRoot == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(worktreeRoot, JujutsuDirName))
	return err == nil && info.IsDir()
}
