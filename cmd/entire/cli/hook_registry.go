// hook_registry.go provides hook command registration for agents.
// The lifecycle dispatcher (DispatchLifecycleEvent) handles all lifecycle events.
// PostTodo is the only hook that's handled directly (not via lifecycle dispatcher).
package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/agent/opencode"
	"github.com/entireio/cli/cmd/entire/cli/agent/pi"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/perf"

	"github.com/spf13/cobra"
)

// currentHookAgentName stores the agent name for the currently executing hook.
// Set by newAgentHookVerbCmdWithLogging before calling the handler.
// This allows handlers to know which agent invoked the hook without guessing.
var currentHookAgentName types.AgentName

// GetCurrentHookAgent returns the agent for the currently executing hook.
// Returns the agent based on the hook command structure (e.g., "entire hooks claude-code ...")
// rather than guessing from directory presence.
// Falls back to GetAgent() if not in a hook context.
func GetCurrentHookAgent() (agent.Agent, error) {
	if currentHookAgentName == "" {
		return nil, errors.New("not in a hook context: agent name not set")
	}

	ag, err := agent.Get(currentHookAgentName)
	if err != nil {
		return nil, fmt.Errorf("getting hook agent %q: %w", currentHookAgentName, err)
	}
	return ag, nil
}

// newAgentHooksCmd creates a hooks subcommand for an agent that implements HookSupport.
// It dynamically creates subcommands for each hook the agent supports.
func newAgentHooksCmd(agentName types.AgentName, handler agent.HookSupport) *cobra.Command {
	// No PersistentPreRun here: it would also run for every command attached
	// to this one that is not a lifecycle verb. title-tee is such a command,
	// and agy fires it on every state change during a turn, so the session
	// scan and redactor construction ran roughly once a second per turn to
	// append one JSON line. The hook session is set up per verb instead.
	cmd := &cobra.Command{
		Use:    string(agentName),
		Short:  handler.Description() + " hook handlers",
		Hidden: true,
	}

	// A distinct flag makes old CLIs reject the plugin copy before dispatch.
	if _, ok := agent.AsPluginHookPolicy(handler); ok {
		cmd.PersistentFlags().Bool(pluginCaptureFlag, false, "called from an agent plugin")
		_ = cmd.PersistentFlags().MarkHidden(pluginCaptureFlag) //nolint:errcheck // just registered
	}
	for _, hookName := range handler.HookNames() {
		cmd.AddCommand(newAgentHookVerbCmdWithLogging(agentName, hookName))
	}

	return cmd
}

// Hook categories reported by getHookType.
const (
	hookTypeAgent    = "agent"
	hookTypeSubagent = "subagent"
)

// getHookType returns the hook type based on the hook name.
// Returns "subagent" for task-related hooks (pre-task, post-task, post-todo,
// subagent-start, subagent-stop) and "agent" for all other agent hooks.
func getHookType(hookName string) string {
	switch hookName {
	case claudecode.HookNamePreTask, claudecode.HookNamePostTask, claudecode.HookNamePostTodo,
		claudecode.HookNameSubagentStart, claudecode.HookNameSubagentStop:
		return hookTypeSubagent
	default:
		return hookTypeAgent
	}
}

// ensureHookGitignore makes sure .entire/.gitignore is in place before a hook
// in a set-up repository writes logs or session metadata under .entire. Only
// TurnStart's EnsureSetup wrote it before, so a hook that reached the
// repository without a prior prompt there (a Stop in another worktree of it)
// left .entire/metadata untracked. In a repository on only through global
// enable it runs only for a session tracked there (see
// skipsUntrackedGlobalOnlySession): a session from elsewhere writes nothing.
// EnsureEntireGitignore reads one small file and writes only when an entry is
// missing, so running it on every hook is cheap and idempotent. A failure is
// logged: it must not block the agent or the commit.
func ensureHookGitignore(ctx context.Context) {
	if err := strategy.EnsureEntireGitignore(ctx); err != nil {
		logging.Warn(ctx, "failed to ensure .entire/.gitignore",
			slog.String("error", err.Error()))
	}
}

// ensureGitHookGitignore is ensureHookGitignore for git hooks, which run on
// every commit and rebase step: it only creates a missing .entire/.gitignore
// and never tops up an existing one, so a repository that commits an older
// copy is not left with a modified tracked file (or a rebase stopped on it)
// by each commit. Agent hooks still add missing entries.
func ensureGitHookGitignore(ctx context.Context) {
	if root, err := entiredir.OpenForRead(ctx); err == nil {
		_, statErr := root.Lstat(entiredir.MustName(".entire/.gitignore"))
		if statErr == nil {
			return
		}
	}
	ensureHookGitignore(ctx)
}

// executeAgentHook runs the core hook execution logic for a given agent and hook name.
// It handles git repo checks, enabled checks, the hook logging context, event
// parsing, and lifecycle dispatch.
// Used by both the registered subcommand path and the RunE fallback for external agents.
// When stampSession is true, it attaches the hook session context itself (used by
// the RunE fallback since it doesn't go through PersistentPreRun). Built-in hook
// verbs pass false because each verb's OWN PersistentPreRun already did it — not
// an inherited one: the shared per-agent command deliberately defines no hook, so
// anything else attached to it (Antigravity's title-tee) is not stamped either.
func executeAgentHook(cmd *cobra.Command, agentName types.AgentName, hookName string, stampSession bool) error {
	// Outside a git repository only global enable records anything (the
	// session's homeless pointer); otherwise skip silently - hooks shouldn't
	// prevent the agent from working. Only git's positive "not a repository"
	// verdict means outside: a bare repository, dubious ownership, a missing
	// git or a canceled context records nothing.
	if _, err := paths.WorktreeRoot(cmd.Context()); err != nil {
		if errors.Is(err, paths.ErrNotARepository) {
			recordHomelessHook(cmd, agentName, hookName, defaultHomelessHookEnv)
		}
		return nil
	}

	setUp := settings.IsSetUpAndEnabled(cmd.Context())
	// Before the set-up gate: an unreadable user settings file is what makes
	// a repository on only through global enable read as not set up.
	if hookName == hookNameSessionStart {
		reportUnreadableUserSettings(cmd, agentName, setUp)
	}

	// Skip if Entire is not set up and enabled. This must fail closed: any
	// settings read error (missing file, corrupted JSON, transient I/O
	// failure) is treated as disabled so a hook never silently falls through
	// to full lifecycle work just because settings couldn't be read. Using
	// IsEnabled here previously failed OPEN on error (`err == nil && !enabled`
	// only short-circuits when the read succeeded), which meant a corrupted
	// or unreadable settings file made every hook invocation pay the full
	// dispatch cost instead of exiting fast (#524).
	// settings.IsSetUpAndEnabled is the same fail-closed gate the git hooks
	// use (see PersistentPreRun in hooks_git_cmd.go).
	if !setUp {
		return nil
	}
	// A repository on only through global enable gets it from the lifecycle
	// dispatcher instead, once the event shows the session is tracked there.
	if !onOnlyByGlobal(cmd.Context()) {
		ensureHookGitignore(cmd.Context())
	}

	if userScopeStepsAside(cmd, agentName, hookName) {
		logging.Debug(cmd.Context(), "user-level hook stepping aside for the project install",
			slog.String("agent", string(agentName)), slog.String("hook", hookName))
		return nil
	}

	if stampSession {
		cmd.SetContext(withHookSession(cmd.Context()))
	}
	cmd.SetContext(withUserScopeHook(cmd.Context(), hookScopeIsUser(cmd)))

	// Initialize logging context with agent name
	ctx := logging.WithAgent(logging.WithComponent(cmd.Context(), "hooks"), agentName)

	// Strategy name for logging
	strategyName := strategy.StrategyNameManualCommit

	hookType := getHookType(hookName)

	// Start root perf span — child spans in lifecycle handlers and strategy
	// methods will automatically nest under this span.
	ctx, span := perf.Start(ctx, hookName,
		slog.String("hook_type", hookType))
	defer span.End()

	logging.Debug(ctx, "hook invoked",
		slog.String("hook", hookName),
		slog.String("hook_type", hookType),
		slog.String("strategy", strategyName),
	)

	// Set the current hook agent so handlers can retrieve it
	currentHookAgentName = agentName
	defer func() { currentHookAgentName = "" }()

	// Use the lifecycle dispatcher for all hooks
	var hookErr error
	ag, agentErr := agent.Get(agentName)
	if agentErr != nil {
		return fmt.Errorf("failed to get agent %q: %w", agentName, agentErr)
	}

	handler, ok := agent.AsHookSupport(ag)
	if !ok {
		return fmt.Errorf("agent %q does not support hooks", agentName)
	}

	// Use cmd.InOrStdin() to support testing with cmd.SetIn()
	event, parseErr := handler.ParseHookEvent(ctx, hookName, cmd.InOrStdin())
	if parseErr != nil {
		return fmt.Errorf("failed to parse hook event: %w", parseErr)
	}

	if event != nil {
		// Cross-agent guard: when Cursor IDE invokes a hook configured under
		// .claude/settings.json (because .cursor/hooks.json is missing), the
		// hook payload's transcript_path proves the session belongs to Cursor.
		// Skip dispatch so the session isn't claimed for the wrong agent (#1262).
		if shouldSkipForwardedHook(ctx, ag, event) {
			logging.Debug(ctx, "skipping forwarded hook: transcript belongs to another agent",
				slog.String("hook", hookName),
				slog.String("firing_agent", string(agentName)),
				slog.String("session_ref", event.SessionRef),
			)
			return nil
		}
		// Lifecycle event — use the generic dispatcher
		hookErr = DispatchLifecycleEvent(ctx, ag, event)
	} else if agentName == agent.AgentNameClaudeCode && hookName == claudecode.HookNamePostTodo {
		// PostTodo is Claude-specific and records nothing; it stays registered so
		// hook configs written by older CLIs keep working until an install prunes them.
		hookErr = handleClaudeCodePostTodo(ctx, cmd.InOrStdin())
	}
	// Other pass-through hooks (nil event, no special handling) are no-ops

	span.RecordError(hookErr)
	return hookErr
}

const pluginCaptureFlag = "plugin-capture"

func isPluginHook(cmd *cobra.Command) bool {
	enabled, err := cmd.Flags().GetBool(pluginCaptureFlag)
	return err == nil && enabled
}

func allowPluginHook(ctx context.Context, name types.AgentName) bool {
	policy := eligiblePluginPolicy(ctx, name)
	if policy == nil {
		return false
	}
	policy.NotePluginRun(ctx)
	return true
}

func eligiblePluginPolicy(ctx context.Context, name types.AgentName) agent.PluginHookPolicy {
	ag, err := agent.Get(name)
	if err != nil {
		return nil
	}
	policy, ok := agent.AsPluginHookPolicy(ag)
	if !ok || !pluginHookEligible(ctx, policy) {
		return nil
	}
	return policy
}

// pluginHookEligible is shared by dispatch and diagnostics. A status query
// must never count as observing a hook.
func pluginHookEligible(ctx context.Context, policy agent.PluginHookPolicy) bool {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil || !settings.IsSetUpAndEnabled(ctx) {
		return false
	}
	rule := settings.UserTierRepoRule(ctx, root)
	return policy.AllowPluginHook(ctx, rule.UserTierTurnsOn(), os.Getenv)
}

// newAgentHookVerbCmdWithLogging creates a command for a specific hook verb with structured logging.
// It uses the lifecycle dispatcher (ParseHookEvent → DispatchLifecycleEvent) as the primary path.
// PostTodo is handled directly as it's Claude-specific and not part of the lifecycle dispatcher.
func newAgentHookVerbCmdWithLogging(agentName types.AgentName, hookName string) *cobra.Command {
	return &cobra.Command{
		Use:         hookName,
		Hidden:      true,
		Short:       "Called on " + hookName,
		Annotations: map[string]string{agentHookAnnotation: agentHookEnabled},
		PersistentPreRun: func(cmd *cobra.Command, _ []string) {
			// On the verb rather than the shared agent command, so only
			// lifecycle verbs pay for it. withHookSession scans session state
			// and loads redactors, so it must not run in a repo that never
			// enabled Entire. Same fail-closed gate the git-hook tree applies
			// before its own call.
			if isPluginHook(cmd) || !settings.IsSetUpAndEnabled(cmd.Context()) {
				return
			}
			if userScopeStepsAside(cmd, agentName, hookName) {
				return
			}
			// SetContext hands the session-stamped context straight to this
			// command's RunE via cmd.Context().
			if isSessionIntentHookVerb(hookName) {
				// It runs on every tool call and writes no checkpoint, so it
				// skips the redaction setup and its log line; recording an
				// intent sets redaction up itself.
				cmd.SetContext(withHookSessionID(cmd.Context()))
				return
			}
			cmd.SetContext(withHookSession(cmd.Context()))
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			plugin := isPluginHook(cmd)
			if plugin && (!hookScopeIsUser(cmd) || !allowPluginHook(cmd.Context(), agentName)) {
				return nil
			}
			return executeAgentHook(cmd, agentName, hookName, plugin)
		},
	}
}

// isSessionIntentHookVerb reports whether hookName is an agent's
// session-intent verb.
func isSessionIntentHookVerb(hookName string) bool {
	return hookName == claudecode.HookNameSessionIntent || hookName == opencode.HookNameSessionIntent || hookName == pi.HookNameSessionIntent
}

// hooksScopeFlag is the hidden --scope flag on `entire hooks`. A user-level
// hook command carries --scope=user/v<N> (see codex.UserScopePrefix); a
// project hook command carries none.
const hooksScopeFlag = "scope"

// userScopeSteppedAsideKey caches userScopeStepsAside's answer for the rest
// of the command, so the verb's PersistentPreRun and RunE ask once.
type userScopeSteppedAsideKey struct{}

// userScopeStepsAside reports whether this hook invocation comes from the
// agent's user-level config while the checkout has its own Entire install
// for the agent (for this event, where the agent reports per event), which
// then handles the event alone. The check is fresh per
// event and stateless, so a project install added or removed mid-session
// takes effect at the next event.
func userScopeStepsAside(cmd *cobra.Command, agentName types.AgentName, hookName string) bool {
	ctx := cmd.Context()
	if cached, ok := ctx.Value(userScopeSteppedAsideKey{}).(bool); ok {
		return cached
	}
	stepAside := false
	if hookScopeIsUser(cmd) {
		if ag, err := agent.Get(agentName); err == nil {
			if perEvent, ok := agent.AsEventHookSuperseder(ag); ok {
				stepAside = perEvent.ProjectHookSupersedesVerb(ctx, hookName)
			} else if installer, ok := agent.AsUserHookInstaller(ag); ok {
				stepAside = installer.ProjectHooksSupersede(ctx)
			}
		}
	}
	cmd.SetContext(context.WithValue(ctx, userScopeSteppedAsideKey{}, stepAside))
	return stepAside
}

// hookNameSessionStart is the session-start verb every agent integration
// registers.
const hookNameSessionStart = "session-start"

// hookScopeIsUser reports whether this hook command carries --scope=user...:
// it comes from the agent's user-level config.
func hookScopeIsUser(cmd *cobra.Command) bool {
	flag := cmd.Flag(hooksScopeFlag)
	return flag != nil && strings.HasPrefix(flag.Value.String(), "user")
}

// userScopeHookKey marks a hook context whose command came from user-level
// config.
type userScopeHookKey struct{}

func withUserScopeHook(ctx context.Context, user bool) context.Context {
	return context.WithValue(ctx, userScopeHookKey{}, user)
}

// isUserScopeHook reports whether the hook running in ctx came from the
// agent's user-level config.
func isUserScopeHook(ctx context.Context) bool {
	user, _ := ctx.Value(userScopeHookKey{}).(bool) //nolint:errcheck // absent means project scope
	return user
}
