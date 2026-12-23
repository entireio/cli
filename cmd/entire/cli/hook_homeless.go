package cli

import (
	"context"
	"log/slog"
	"os"
	"runtime"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"

	"github.com/spf13/cobra"
)

// homelessHookEnv is what recordHomelessHook asks of the host, swappable in
// tests.
type homelessHookEnv struct {
	goos  string
	getwd func() (string, error)
	// spawnSessionRef starts the detached session ref write.
	spawnSessionRef func(strategy.SessionRefRequest)
	// now is the hook's time.
	now func() time.Time
}

var defaultHomelessHookEnv = homelessHookEnv{
	goos:            runtime.GOOS,
	getwd:           os.Getwd, //nolint:forbidigo // the start directory is not in a repository
	spawnSessionRef: spawnSessionRef,
	now:             time.Now,
}

// recordHomelessHook handles an agent hook fired outside any repository.
// Only global enable records anything there, and the cheap checks run first
// so a developer without it pays no file I/O beyond its own settings file:
// nothing on Windows (not supported yet), nothing without global enable,
// nothing when the agent does not publish its session ID (a commit could
// never name the session). The hook's stdin is parsed next (with the
// homeless logger installed, so the agent's parse warnings never reach the
// hook's stderr), and only session start, turn start, turn end and session
// end go on to the costlier step, the folder and org rules (which list
// worktrees): every other hook, such as a session-intent or task hook, stops
// there. A folder rule that turns the start directory off, or an org rule
// (record_orgs) with no folder rule turning it on, then records nothing.
// Otherwise the event starts the detached child that writes the session's
// ref to the personal store (no git call in the hook). The ref is the
// session's only record: a commit hook finds the session by it. Best effort:
// it never fails the hook.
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
	// Before parsing: an agent's parse warnings (no worktree root here) go to
	// the homeless log, not the hook's stderr. No file exists until a line is
	// written.
	installLogger(cmd, newHomelessLogger)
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
	if !homelessFolderRecorded(cmd.Context(), cwd) {
		return
	}
	ctx := hookCtx()
	if kind == strategy.SessionRefSessionStart {
		strategy.RemoveLegacyHomelessPointers(ctx)
	}
	logging.Debug(ctx, "recording a session event outside any repository",
		slog.String("session_id", event.SessionID), slog.String("hook", hookName))
	// No SessionRef is no reason to skip the write (Pi's turn end outside a
	// repository and Copilot's session end name none): the child then finds
	// the session's file in the agent's store itself.
	env.spawnSessionRef(strategy.SessionRefRequest{
		SessionID: event.SessionID, Agent: agentName, TranscriptPath: event.SessionRef,
		StartDir: cwd, StartedAt: env.now().UTC(), Event: kind,
	})
}

// homelessFolderRecorded applies the user's recording rules to a start
// directory outside any repository, as for a repository: a folder rule
// decides when one matches; otherwise global enable does, unless an org rule
// (record_orgs) narrows it. A folder has no remote, so it is in no org, and an
// invalid org rule records nothing global enable alone would have.
func homelessFolderRecorded(ctx context.Context, dir string) bool {
	rule := settings.UserTierRepoRule(ctx, dir)
	if rule.Enabled != nil && !*rule.Enabled {
		return false
	}
	if rule.Source != settings.RuleGlobal {
		return true
	}
	orgs := settings.LoadRecordingRule(ctx)
	return !orgs.OrgsInvalid && len(orgs.Orgs) == 0
}

// homelessEventKind maps the lifecycle events that write a homeless
// session's ref; every other event records nothing.
func homelessEventKind(t agent.EventType) (strategy.SessionRefEvent, bool) {
	switch t { //nolint:exhaustive // every other event records nothing
	case agent.SessionStart:
		return strategy.SessionRefSessionStart, true
	case agent.TurnStart:
		return strategy.SessionRefTurnStart, true
	case agent.TurnEnd:
		return strategy.SessionRefTurnEnd, true
	case agent.SessionEnd:
		return strategy.SessionRefSessionEnd, true
	default:
		return "", false
	}
}
