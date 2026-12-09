package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/pi"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/validation"
)

// agentHookAnnotation marks the lifecycle verbs under `entire hooks <agent>`,
// the commands followSessionHome may move.
const agentHookAnnotation = "entire_agent_hook"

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
// move does not land in, in this same repository) leaves the hook where it
// is: in a bare repository that records nothing and exits 0. The one error is
// failing to return from a move that did not hold: the hook must not then run
// in a directory it just rejected.
func followSessionHome(cmd *cobra.Command) error {
	if cmd.Annotations[agentHookAnnotation] != annotationTrue {
		return nil
	}
	ctx := cmd.Context()
	if _, err := paths.WorktreeRoot(ctx); !errors.Is(err, paths.ErrNoWorkTree) {
		return nil
	}

	// The handler parses the same payload later, from cmd.InOrStdin().
	raw, err := agent.ReadHookInputRaw(cmd.InOrStdin())
	cmd.SetIn(bytes.NewReader(raw))
	if err != nil {
		return nil //nolint:nilerr // no payload names a session to follow; the handler reports it
	}
	sessionID := hookPayloadSessionID(types.AgentName(cmd.Parent().Name()), raw)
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
	// Exported GIT_DIR or GIT_WORK_TREE still select the repository after the
	// move, and are honoured; if they point elsewhere, the home is not what
	// git resolves here, so the hook goes back to where it fired.
	root, rootErr := paths.WorktreeRoot(ctx)
	after, commonErr := gitdir.CommonDir(ctx)
	if rootErr == nil && commonErr == nil && sameDirectory(root, home) && sameDirectory(after, commonDir) {
		return nil
	}
	if !moveTo(from) {
		return fmt.Errorf("could not return to %s from %s, which is not this session's home", from, home)
	}
	return nil
}

// hookPayloadSessionID returns the session an agent's hook payload names, by
// the agent's own rule, without handling the event: handling it here, before
// the move, would resolve paths from the bare repository. Every agent with
// user-level hooks sends session_id, except Pi, whose extension sends only
// the session file.
func hookPayloadSessionID(agentName types.AgentName, raw []byte) string {
	if agentName == agent.AgentNamePi {
		return pi.HookPayloadSessionID(raw)
	}
	var payload struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	return payload.SessionID
}

// annotationTrue is the value boolean command annotations carry.
const annotationTrue = "true"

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
