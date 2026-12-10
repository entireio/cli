package cli

import (
	"os"
	"path"
	"runtime"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	"github.com/spf13/cobra"
)

// homelessHookEnv is what recordHomelessHook asks of the host, swappable in
// tests.
type homelessHookEnv struct {
	goos         string
	getwd        func() (string, error)
	resolveOwner func() (proclive.Identity, bool)
}

var defaultHomelessHookEnv = homelessHookEnv{
	goos:         runtime.GOOS,
	getwd:        os.Getwd, //nolint:forbidigo // the start directory is not in a repository
	resolveOwner: proclive.ResolveOwner,
}

// homelessLogDir is where hooks outside a repository log, under the user
// cache: there is no .entire to log in, and the start directory is the
// user's, never Entire's.
var homelessLogDir = path.Join(logging.LogsName, "homeless")

// recordHomelessHook handles an agent hook fired outside any repository.
// Only global enable records anything there, and the checks run before any
// other read so a developer without it pays no file I/O beyond its own
// settings file: nothing on Windows (no process introspection), nothing
// without global enable, nothing when a folder rule turns the start
// directory off, nothing when the agent process cannot be identified or its
// agent does not publish its session ID. Otherwise session start, turn start,
// turn end and session end update the session's homeless pointer; other
// hooks do nothing. Best effort: it never fails the hook.
func recordHomelessHook(cmd *cobra.Command, agentName types.AgentName, hookName string, env homelessHookEnv) {
	if env.goos == windowsGOOS {
		return
	}
	ctx := cmd.Context()
	if !settings.UserTierEnablesEverywhere(ctx) {
		return
	}
	cwd, err := env.getwd()
	if err != nil {
		return
	}
	if rule := settings.UserTierRepoRule(ctx, cwd); rule.Enabled != nil && !*rule.Enabled {
		return
	}
	ag, err := agent.Get(agentName)
	if err != nil {
		return
	}
	handler, ok := agent.AsHookSupport(ag)
	if !ok {
		return
	}
	if _, publishes := agent.AsCallerSessionIdentifier(ag); !publishes {
		return
	}
	owner, ok := env.resolveOwner()
	if !ok {
		return
	}
	if logging.LoggerFromContext(ctx) == nil {
		if l, err := logging.New(logging.Config{Root: userdirs.CacheRoot, Dir: homelessLogDir, Level: resolveLogLevel(ctx)}); err == nil {
			ctx = logging.WithLogger(ctx, l)
			cmd.SetContext(ctx) // main closes the logger on the command's context
		}
	}
	ctx = logging.WithAgent(logging.WithComponent(ctx, "hooks"), agentName)
	event, err := handler.ParseHookEvent(ctx, hookName, cmd.InOrStdin())
	if err != nil || event == nil || event.SessionID == "" {
		return
	}
	var kind strategy.HomelessEventKind
	switch event.Type { //nolint:exhaustive // every other event records nothing
	case agent.SessionStart:
		kind = strategy.HomelessSessionStart
	case agent.TurnStart:
		kind = strategy.HomelessTurnStart
	case agent.TurnEnd:
		kind = strategy.HomelessTurnEnd
	case agent.SessionEnd:
		kind = strategy.HomelessSessionEnd
	default:
		return
	}
	strategy.RecordCrossRepoOwner(ctx, event.SessionID, &strategy.HomelessEvent{
		Kind: kind, AgentType: ag.Type(), Owner: owner, TurnID: event.TurnID,
	})
}
