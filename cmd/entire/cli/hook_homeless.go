package cli

import (
	"context"
	"log/slog"
	"os"
	"runtime"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"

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

// recordHomelessHook handles an agent hook fired outside any repository.
// Only global enable records anything there, and the cheap checks run first
// so a developer without it pays no file I/O beyond its own settings file:
// nothing on Windows (no process introspection), nothing without global
// enable, nothing when the agent does not publish its session ID. The hook's
// stdin is parsed next, and only session start, turn start, turn end and
// session end go on to the costlier steps (the folder rules, which list
// worktrees, the owner lookup and the logger): every other hook, such as a
// session-intent or task hook, stops there. A folder rule that turns the
// start directory off, or an agent process that cannot be identified, then
// records nothing. Otherwise the event updates the session's homeless
// pointer. Best effort: it never fails the hook.
func recordHomelessHook(cmd *cobra.Command, agentName types.AgentName, hookName string, env homelessHookEnv) {
	if env.goos == windowsGOOS {
		return
	}
	if !settings.UserTierEnablesEverywhere(cmd.Context()) {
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
	hookCtx := func() context.Context {
		return logging.WithAgent(logging.WithComponent(cmd.Context(), "hooks"), agentName)
	}
	event, err := handler.ParseHookEvent(hookCtx(), hookName, cmd.InOrStdin())
	if err != nil || event == nil || event.SessionID == "" {
		return
	}
	kind, ok := homelessEventKind(event.Type)
	if !ok {
		return
	}
	cwd, err := env.getwd()
	if err != nil {
		return
	}
	if rule := settings.UserTierRepoRule(cmd.Context(), cwd); rule.Enabled != nil && !*rule.Enabled {
		return
	}
	owner, ok := env.resolveOwner()
	if !ok {
		return
	}
	installLogger(cmd, newHomelessLogger)
	ctx := hookCtx()
	strategy.RecordHomelessOwner(ctx, event.SessionID, strategy.HomelessEvent{
		Kind: kind, AgentType: ag.Type(), Owner: owner,
		TurnID: event.TurnID, TranscriptPath: event.SessionRef,
	})
	logging.Debug(ctx, "recorded a session event outside any repository",
		slog.String("session_id", event.SessionID), slog.String("hook", hookName))
}

// homelessEventKind maps the lifecycle events a homeless pointer records;
// every other event records nothing.
func homelessEventKind(t agent.EventType) (strategy.HomelessEventKind, bool) {
	switch t { //nolint:exhaustive // every other event records nothing
	case agent.SessionStart:
		return strategy.HomelessSessionStart, true
	case agent.TurnStart:
		return strategy.HomelessTurnStart, true
	case agent.TurnEnd:
		return strategy.HomelessTurnEnd, true
	case agent.SessionEnd:
		return strategy.HomelessSessionEnd, true
	default:
		return 0, false
	}
}
