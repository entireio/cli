package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/validation"
)

// agentHookAnnotation marks the lifecycle verbs under `entire hooks <agent>`,
// the commands followSessionHome may move.
const (
	agentHookAnnotation = "entire_agent_hook"
	agentHookEnabled    = "true"
)

// followSessionHome moves an agent hook that fired in a bare repository into
// its session's home worktree, so the hook runs exactly as if it had fired
// there.
//
// Agents run hooks in the session's current directory, which follows the
// agent's own `cd`. In a bare-clone layout an agent that cds to the clone's
// root (or into .bare) leaves its session where git has no work tree, and so
// no `.entire`. The session itself is still known: its state lives in the
// repository's common dir, recording its home. Recording follows the session,
// not the directory its hook happens to fire in.
//
// It changes the process directory rather than threading a root through,
// because the root is found from the process directory in many places
// (paths.WorktreeRoot, gitdir.CommonDir, and the git subprocesses that run
// without a Dir), and moving one of them but not another would write into the
// wrong place. A hook process does this one job and exits.
//
// Runs before the `.entire` check, which then validates the home's `.entire`
// as it would for a hook fired there. Anything that cannot be confirmed (no
// payload, no state for the session, a home git does not list or that the
// move does not land in, in this same repository, or that no longer holds the
// session's marker) leaves the hook where it is: in a bare repository that
// records nothing and exits 0. The errors are failing to return from a move
// that did not hold, since the hook must not then run in a directory it just
// rejected, and failing to drop selectors that misdescribe a bare repository.
func followSessionHome(cmd *cobra.Command) error {
	if cmd.Annotations[agentHookAnnotation] != agentHookEnabled {
		return nil
	}
	ctx := cmd.Context()
	if err := dropSelectorsInBareRepository(ctx); err != nil {
		return err
	}
	if _, err := paths.WorktreeRoot(ctx); !errors.Is(err, paths.ErrNoWorkTree) {
		return nil
	}

	// The handler parses the same payload later, from cmd.InOrStdin().
	raw, err := agent.ReadHookInputRaw(cmd.InOrStdin())
	cmd.SetIn(bytes.NewReader(raw))
	if err != nil {
		return nil //nolint:nilerr // no payload names a session to follow; the handler reports it
	}
	ag, err := agent.Get(types.AgentName(cmd.Parent().Name()))
	if err != nil {
		return nil //nolint:nilerr // not a built-in agent: nothing to follow
	}
	installer, ok := agent.AsUserHookInstaller(ag)
	if !ok {
		return nil // no user-level hooks, so none fire outside a worktree's own config
	}
	sessionID := installer.HookSessionID(raw)
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return nil //nolint:nilerr // no valid session to follow; the handler reports the payload
	}
	home, ok := strategy.ResolveSessionHomeWorktree(ctx, sessionID)
	if !ok {
		return nil
	}

	commonDir, err := gitdir.CommonDir(ctx)
	if err != nil {
		return nil //nolint:nilerr // unconfirmable: stay where the hook fired
	}
	from, err := os.Getwd() //nolint:forbidigo // the directory to return to if the move does not hold
	if err != nil {
		return nil //nolint:nilerr // without a way back, do not move
	}
	if !moveTo(home) {
		return nil
	}
	if landedAtHome(ctx, sessionID, home, commonDir) {
		return nil
	}
	if !moveTo(from) {
		return fmt.Errorf("could not return to %s from %s, which is not this session's home", from, home)
	}
	return nil
}

// dropSelectorsInBareRepository removes inherited repository selectors
// (GIT_DIR, GIT_COMMON_DIR, GIT_WORK_TREE, GIT_INDEX_FILE) from an agent hook
// that fired in a bare repository.
//
// Selectors can make git describe a bare repository as a work tree: with only
// GIT_COMMON_DIR set to a bare-clone root's own .bare, git reports the root as
// the top level of a non-bare repository, and the hook would write `.entire`
// into it. Only a bare repository drops them (inBareRepository), so selectors
// that name a work tree for any other directory (a home-directory dotfiles
// repository, a hook git itself runs) are honoured as before. Once dropped,
// the hook is one fired in the bare repository: it follows the session home or
// records nothing. They are removed from this hook's process, rather than from
// one subprocess, because every later git call in the hook would otherwise
// inherit them; the agent and the next hook it runs keep them.
func dropSelectorsInBareRepository(ctx context.Context) error {
	selectorFree := gitrepo.EnvWithoutRepoOverrides()
	inherited := os.Environ()
	if len(selectorFree) == len(inherited) || !inBareRepository(ctx, selectorFree) {
		return nil
	}
	for _, kv := range inherited {
		if slices.Contains(selectorFree, kv) {
			continue
		}
		name, _, _ := strings.Cut(kv, "=")
		if err := os.Unsetenv(name); err != nil {
			return fmt.Errorf("could not drop %s, which misdescribes this bare repository: %w", name, err)
		}
	}
	paths.ClearWorktreeRootCache()
	gitdir.ClearCache()
	return nil
}

// inBareRepository reports whether the hook's directory is in a bare
// repository, whatever the inherited selectors say, by asking git without
// them. Under safe.bareRepository=explicit git refuses to answer inside one,
// and its refusal ("cannot use bare repository") is itself the answer: it is
// recognised by its text, in C messages. Any other failure to find out is
// "no", and the selectors are honoured.
func inBareRepository(ctx context.Context, selectorFree []string) bool {
	probe := execx.NonInteractive(ctx, "git", "rev-parse", "--is-bare-repository")
	probe.Env = paths.EnvWithCMessages(selectorFree)
	out, err := probe.Output()
	if err == nil {
		bare, perr := strconv.ParseBool(strings.TrimSpace(string(out)))
		return perr == nil && bare
	}
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && bytes.Contains(exitErr.Stderr, []byte("cannot use bare repository"))
}

// landedAtHome reports whether the hook, just moved to home, is in sessionID's
// home: git resolves home as the worktree root and the same commonDir there,
// and the worktree holds the session's marker. Exported GIT_DIR or
// GIT_WORK_TREE still select the repository after the move, and are honoured;
// if they point elsewhere, the home is not what git resolves here. The marker
// is checked again because the home could have been removed, and another
// worktree added at its path, since it was resolved.
func landedAtHome(ctx context.Context, sessionID, home, commonDir string) bool {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil || !sameDirectory(root, home) {
		return false
	}
	after, err := gitdir.CommonDir(ctx)
	if err != nil || !sameDirectory(after, commonDir) {
		return false
	}
	return strategy.SessionHomeAt(ctx, sessionID, root)
}

// moveTo changes the process directory, keeping PWD in step for the
// subprocesses Go starts without setting it.
func moveTo(dir string) bool {
	if err := os.Chdir(dir); err != nil {
		return false
	}
	_ = os.Setenv("PWD", dir) // advisory: children re-derive it from their directory
	return true
}

// sameDirectory reports whether a and b name the same directory once
// symlinks are resolved (git prints resolved paths; a recorded one may not be).
func sameDirectory(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && filepath.Clean(ra) == filepath.Clean(rb)
}
