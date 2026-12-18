// Package repobinding reads and writes entire.context, the git config key that
// binds a repository to a saved login context.
//
// It shells out to git rather than reading config files itself, so includeIf
// rules, every config scope, `git -c` (which reaches a remote helper through
// GIT_CONFIG_PARAMETERS) and the repository selectors git exports to hooks and
// remote helpers all apply exactly as they do for git.
package repobinding

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/cli/cmd/entire/cli/gitexec"
)

// ErrNotInRepo is returned by RequireRepo outside a git repository.
var ErrNotInRepo = errors.New("not inside a git repository")

// Install makes contexts.Active consult Lookup for the current repository.
func Install() {
	contexts.SetRepoBindingLookup(func() (contexts.RepoBinding, error) {
		return Lookup(context.Background())
	})
}

// commandLineOrigin is the origin git reports for `git -c` values.
const commandLineOrigin = "command line:"

// Lookup returns the entire.context in effect for the current repository. It
// is zero when the key is unset, or when the process is outside a repository
// and the value does not come from `git -c`.
func Lookup(ctx context.Context) (contexts.RepoBinding, error) {
	return lookup(ctx, "", nil)
}

// RequireRepo fails with ErrNotInRepo unless the current directory is inside a
// git repository, bare repositories included.
func RequireRepo(ctx context.Context) error {
	in, err := inRepo(ctx, "", nil)
	if err != nil {
		return err
	}
	if !in {
		return ErrNotInRepo
	}
	return nil
}

// SetLocal writes name as entire.context in the current repository's own
// config, which all of its worktrees share.
func SetLocal(ctx context.Context, name string) error {
	return setLocal(ctx, "", nil, name)
}

// UnsetLocal removes entire.context from the current repository's own config.
// It reports false when there was none there to remove.
func UnsetLocal(ctx context.Context) (bool, error) {
	return unsetLocal(ctx, "", nil)
}

// Describe names where a binding came from, for messages: "entire.context in
// .git/config", or "entire.context (command line)" for `git -c`.
func Describe(origin string) string {
	if file, ok := strings.CutPrefix(origin, "file:"); ok {
		return contexts.RepoBindingKey + " in " + file
	}
	if label := strings.TrimSuffix(strings.TrimSpace(origin), ":"); label != "" {
		return contexts.RepoBindingKey + " (" + label + ")"
	}
	return contexts.RepoBindingKey
}

func lookup(ctx context.Context, dir string, env []string) (contexts.RepoBinding, error) {
	out, err := gitexec.RunEnv(ctx, dir, env, "config", "--show-origin", "-z", "--get", contexts.RepoBindingKey)
	if exitCode(err) == 1 {
		return contexts.RepoBinding{}, nil
	}
	if err != nil {
		return contexts.RepoBinding{}, fmt.Errorf("read %s: %w", contexts.RepoBindingKey, err)
	}
	fields := strings.Split(out, "\x00")
	if len(fields) < 2 {
		return contexts.RepoBinding{}, fmt.Errorf("read %s: unexpected output %q", contexts.RepoBindingKey, out)
	}
	b := contexts.RepoBinding{Name: fields[1], Origin: fields[0]}
	if b.Origin == commandLineOrigin {
		return b, nil
	}
	in, err := inRepo(ctx, dir, env)
	if err != nil {
		return contexts.RepoBinding{}, err
	}
	if !in {
		return contexts.RepoBinding{}, nil
	}
	return b, nil
}

func inRepo(ctx context.Context, dir string, env []string) (bool, error) {
	_, err := gitexec.RunEnv(ctx, dir, env, "rev-parse", "--git-dir")
	switch {
	case err == nil:
		return true, nil
	case exitCode(err) == 128:
		return false, nil
	default:
		return false, fmt.Errorf("find git repository: %w", err)
	}
}

func setLocal(ctx context.Context, dir string, env []string, name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("context name is required")
	}
	if _, err := gitexec.RunEnv(ctx, dir, env, "config", "--local", "--replace-all", contexts.RepoBindingKey, name); err != nil {
		return fmt.Errorf("write %s: %w", contexts.RepoBindingKey, err)
	}
	return nil
}

func unsetLocal(ctx context.Context, dir string, env []string) (bool, error) {
	_, err := gitexec.RunEnv(ctx, dir, env, "config", "--local", "--unset-all", contexts.RepoBindingKey)
	switch {
	case err == nil:
		return true, nil
	case exitCode(err) == 5:
		return false, nil
	default:
		return false, fmt.Errorf("remove %s: %w", contexts.RepoBindingKey, err)
	}
}

func exitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return 0
}
