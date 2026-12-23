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
	"github.com/entireio/cli/cmd/entire/cli/validation"

	"github.com/spf13/cobra"
)

// homelessHookEnv is what recordHomelessHook asks of the host, swappable in
// tests.
type homelessHookEnv struct {
	goos         string
	getwd        func() (string, error)
	resolveOwner func() (proclive.Identity, bool)
	// spawnSessionRef starts the detached session ref write.
	spawnSessionRef func(strategy.SessionRefRequest)
}

var defaultHomelessHookEnv = homelessHookEnv{
	goos:            runtime.GOOS,
	getwd:           os.Getwd, //nolint:forbidigo // the start directory is not in a repository
	resolveOwner:    proclive.ResolveOwner,
	spawnSessionRef: spawnSessionRef,
}

// recordHomelessHook handles an agent hook fired outside any repository.
// Only global enable records anything there, and the cheap checks run first
// so a developer without it pays no file I/O beyond its own settings file:
// nothing on Windows (no process introspection), nothing without global
// enable, nothing when the agent does not publish its session ID. The hook's
// stdin is parsed next (with the homeless logger installed, so the agent's
// parse warnings never reach the hook's stderr), and only session start, turn
// start, turn end and session end go on to the costlier steps (the folder
// and org rules, which list worktrees, and the owner lookup): every other
// hook, such as a session-intent or task hook, stops there. A folder rule
// that turns the start directory off, an org rule (record_orgs) with no
// folder rule turning it on, or an agent process that cannot be identified,
// then records nothing. Otherwise the event updates the session's homeless
// pointer, and a turn end or session end starts the detached child that
// writes the session's ref to the personal store (no git call in the hook).
// Best effort: it never fails the hook.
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
	owner, ok := env.resolveOwner()
	if !ok {
		return
	}
	ctx := hookCtx()
	started, ended := strategy.RecordHomelessOwner(ctx, event.SessionID, strategy.HomelessEvent{
		Kind: kind, AgentType: ag.Type(), Owner: owner,
		TurnID: event.TurnID,
	})
	logging.Debug(ctx, "recorded a session event outside any repository",
		slog.String("session_id", event.SessionID), slog.String("hook", hookName))
	// No SessionRef is no reason to skip the write (Pi's turn end outside a
	// repository and Copilot's session end name none): the child then finds
	// the session's file in the agent's store itself.
	if started.IsZero() || (kind != strategy.HomelessTurnEnd && kind != strategy.HomelessSessionEnd) {
		return
	}
	env.spawnSessionRef(strategy.SessionRefRequest{
		SessionID: event.SessionID, Agent: agentName, TranscriptPath: event.SessionRef,
		StartDir: cwd, StartedAt: started, Ended: ended, Owner: owner,
	})
}

// homelessSkippedRepoParseIsPure lists the agents whose ParseHookEvent only
// reads: the repository is excluded, so a parser that stages files in it
// (Pi and OpenCode copy transcripts into .entire/tmp, Factory AI Droid keeps
// tool state there, external agents run their own binary) must not run.
// Their turns end at the next homeless hook instead. A new agent is left out
// until its parser is known to write nothing.
var homelessSkippedRepoParseIsPure = map[types.AgentName]bool{
	agent.AgentNameClaudeCode:  true,
	agent.AgentNameCodex:       true,
	agent.AgentNameCopilotCLI:  true,
	agent.AgentNameCursor:      true,
	agent.AgentNameAntigravity: true,
}

// syncHomelessEndFromSkippedRepo ends the homeless session's turn, or the
// session, when its turn end or session end fires in a repository that
// records nothing (its settings turn Entire off, or it is not set up): the
// lifecycle dispatcher, which syncs the pointer elsewhere, never runs there,
// and a pointer left in progress would let the session's later commits in a
// recorded repository link. It only updates an existing pointer
// (strategy.SyncHomelessPointerFromRepo) and writes nothing in the
// repository: parse warnings go to the homeless log. Best effort.
func syncHomelessEndFromSkippedRepo(cmd *cobra.Command, agentName types.AgentName, hookName string) {
	if runtime.GOOS == windowsGOOS || !homelessSkippedRepoParseIsPure[agentName] ||
		!settings.UserTierEnablesEverywhere(cmd.Context()) {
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
	installLogger(cmd, newHomelessLogger)
	ctx := logging.WithAgent(logging.WithComponent(cmd.Context(), "hooks"), agentName)
	event, err := handler.ParseHookEvent(ctx, hookName, cmd.InOrStdin())
	if err != nil || event == nil || validation.ValidateSessionID(event.SessionID) != nil {
		return
	}
	kind, ok := homelessEventKind(event.Type)
	if !ok || (kind != strategy.HomelessTurnEnd && kind != strategy.HomelessSessionEnd) {
		return
	}
	strategy.SyncHomelessPointerFromRepo(ctx, event.SessionID, strategy.HomelessEvent{
		Kind: kind, AgentType: ag.Type(), TurnID: event.TurnID,
	}, proclive.ResolveOwner)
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
