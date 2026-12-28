// hook_guard.go protects against cross-agent hook forwarding. Cursor IDE
// invokes any hook configured under .claude/settings.json or .cursor/hooks.json
// for the active session — when only one of those files is installed, the
// other agent's hook command receives the event. shouldSkipForwardedHook
// detects this by inspecting the transcript path: if it lives inside another
// registered agent's session directory, the firing agent is forwarded and
// must no-op so the session isn't claimed for the wrong agent (#1262).
//
// Devin also runs Claude Code's hooks but names no transcript, so those are
// recognized by its environment instead (see devinHandlesHook).
package cli

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/external"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

const (
	// devinAgentName is the external agent for the Devin CLI (entire-agent-devin).
	devinAgentName types.AgentName = "devin"
	// devinProjectDirEnv is set by Devin for every hook it runs.
	devinProjectDirEnv = "DEVIN_PROJECT_DIR"
	// devinGuardTimeout bounds the plugin calls made to check Devin's hooks.
	devinGuardTimeout = 5 * time.Second
)

// shouldSkipForwardedHook reports whether the firing agent should ignore this
// event because it belongs to a different agent: the transcript path proves it,
// or Devin fired Claude Code's hook and its own hook handles the event. Returns
// false when:
//   - event has no SessionRef and Devin does not handle it (fail open)
//   - SessionRef is not inside any registered agent's session directory
//   - SessionRef belongs to the firing agent itself
//   - the worktree root cannot be resolved (fail open; downstream
//     handlers will surface the error)
func shouldSkipForwardedHook(ctx context.Context, ag agent.Agent, event *agent.Event) bool {
	if ag == nil || event == nil {
		return false
	}
	if event.SessionRef == "" {
		// Only for events the dispatcher's ownership check lets through: it drops
		// the others once the session is Devin's, without running the plugin.
		return ag.Name() == agent.AgentNameClaudeCode &&
			eventBypassesAgentOwnershipCheck(event.Type) && devinHandlesHook(ctx)
	}
	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return false
	}
	owner, ok := agent.AgentForTranscriptPath(event.SessionRef, repoRoot)
	if !ok {
		return false
	}
	return owner.Name() != ag.Name()
}

// devinHandlesHook reports whether Devin is running this hook and Entire's own
// Devin hooks also record the session, in which case handling both would store
// every prompt twice. The caller has checked that the event names no transcript,
// which Claude Code always does: a Claude Code session started from inside Devin
// inherits its environment but is not Devin's.
//
// Anything short of a working Devin integration returns false, so the session
// is still recorded through Claude Code's hooks.
func devinHandlesHook(ctx context.Context) bool {
	if os.Getenv(devinProjectDirEnv) == "" || !settings.IsExternalAgentsEnabled(ctx) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, devinGuardTimeout)
	defer cancel()
	// Named, so no other plugin is executed. The setting that allows running
	// plugins at all was checked above.
	if err := external.DiscoverAndRegisterNamedAlways(ctx, devinAgentName); err != nil {
		logging.Debug(ctx, "could not load the Devin agent", slog.String("error", err.Error()))
		return false
	}
	devin, err := agent.Get(devinAgentName)
	if err != nil {
		return false // not installed
	}
	hooks, ok := agent.AsHookSupport(devin)
	if !ok {
		return false
	}
	installed, err := hooks.AreHooksInstalled(ctx)
	if err != nil {
		logging.Debug(ctx, "could not check Devin's hooks", slog.String("error", err.Error()))
		return false
	}
	return installed
}
