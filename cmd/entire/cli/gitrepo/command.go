package gitrepo

import (
	"context"
	"os/exec"
	"path/filepath"

	"github.com/entireio/cli/cmd/entire/cli/execx"
)

// worktreeGitCommand builds a git subprocess that targets worktreeRoot with
// -C, ignores repository selectors exported by a hook's environment
// (EnvWithoutRepoOverrides), and really dies when ctx is cancelled: these run
// on agent hook paths, where a hung clean filter or `git check-ignore` must
// not outlive the hook's budget (execx.TerminateOnCancel kills the process
// group and force-closes the pipes).
//
// A root marked with WithExplicitGitDir is targeted with --git-dir instead.
func worktreeGitCommand(ctx context.Context, worktreeRoot string, args ...string) *exec.Cmd {
	target := explicitGitDirArgs(ctx, worktreeRoot)
	if target == nil {
		target = []string{"-C", worktreeRoot}
	}
	cmd := exec.CommandContext(ctx, "git", append(target, args...)...)
	cmd.Env = EnvWithoutRepoOverrides()
	execx.TerminateOnCancel(cmd)
	return cmd
}

type explicitGitDirKey struct{}

// WithExplicitGitDir marks dir, a bare repository the caller owns and names
// by path (the personal store), so the git subprocesses this package runs
// against it name it with --git-dir rather than discovering it from -C. Git
// refuses that discovery under safe.bareRepository=explicit. Opt-in: a bare
// root that comes from the repository being worked in is never marked, and
// keeps git's refusal.
func WithExplicitGitDir(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, explicitGitDirKey{}, filepath.Clean(dir))
}

// explicitGitDirArgs returns the --git-dir arguments naming root when ctx
// marks it (WithExplicitGitDir), and nil otherwise.
func explicitGitDirArgs(ctx context.Context, root string) []string {
	if dir, ok := ctx.Value(explicitGitDirKey{}).(string); ok && dir == filepath.Clean(root) {
		return []string{"--git-dir", dir}
	}
	return nil
}
