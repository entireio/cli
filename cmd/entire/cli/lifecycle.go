// lifecycle.go implements the generic lifecycle event dispatcher.
// It routes normalized events from any agent to the appropriate framework actions.
//
// The dispatcher inverts the current flow from "agent handler calls framework functions"
// to "framework dispatcher calls agent methods." Agents are passive data providers;
// the dispatcher handles all orchestration: state transitions, strategy calls,
// file change detection, metadata generation.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/cloudsession"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/provenance"
	"github.com/entireio/cli/cmd/entire/cli/review"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/perf"
	transcriptlib "github.com/entireio/cli/transcript"
)

// eventBypassesAgentOwnershipCheck reports whether an event must run
// regardless of the recorded session-owning agent:
//   - SessionStart fires before SessionState exists; the hint file dedup
//     in handleLifecycleSessionStart already prevents a duplicate banner.
//   - TurnStart needs to reach InitializeSession so transcript-path
//     resolution can repair a wrongly-set AgentType. Skipping here would
//     lock in a bad state.
func eventBypassesAgentOwnershipCheck(t agent.EventType) bool {
	return t == agent.SessionStart || t == agent.TurnStart
}

// DispatchLifecycleEvent routes a normalized lifecycle event to the appropriate handler.
// Returns nil if the event was handled successfully.
func DispatchLifecycleEvent(ctx context.Context, ag agent.Agent, event *agent.Event) error {
	if ag == nil {
		return errors.New("agent cannot be nil")
	}
	if event == nil {
		return errors.New("event cannot be nil")
	}

	// Reject path-unsafe identifiers once, here, before any handler uses them to
	// build filesystem paths. Handlers historically validated individually,
	// which is fragile — handleLifecycleTurnEnd builds .entire/metadata/<id>/
	// via os.MkdirAll + os.WriteFile, and handleLifecycleSubagentEnd builds a
	// subagent transcript path from SubagentID and reads it, without their own
	// checks. Centralizing the guard covers every handler (and any future one)
	// uniformly. Empty IDs pass through: handlers apply their own empty-handling
	// (e.g. TurnEnd falls back to a safe constant; SubagentEnd skips the path).
	if event.SessionID != "" {
		if err := validation.ValidateSessionID(event.SessionID); err != nil {
			return fmt.Errorf("invalid session ID in %s event: %w", event.Type, err)
		}
	}
	if event.ToolUseID != "" {
		if err := validation.ValidateToolUseID(event.ToolUseID); err != nil {
			return fmt.Errorf("invalid tool use ID in %s event: %w", event.Type, err)
		}
	}
	if event.SubagentID != "" {
		if err := validation.ValidateAgentID(event.SubagentID); err != nil {
			return fmt.Errorf("invalid subagent ID in %s event: %w", event.Type, err)
		}
	}

	if skipsUntrackedGlobalOnlySession(ctx, event) {
		logging.Info(logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name()),
			"skipping hook for a session this global-only repository does not track",
			slog.String("event", event.Type.String()),
			slog.String("session_id", event.SessionID))
		return nil
	}
	if onOnlyByGlobal(ctx) {
		ensureHookGitignore(ctx)
	}

	// Filter forwarded hooks: when Cursor IDE forwards events to both
	// .cursor/hooks.json and .claude/settings.json, only the agent that owns
	// the session should process them — otherwise checkpoints, metadata
	// writes, and step counts double.
	if event.SessionID != "" && !eventBypassesAgentOwnershipCheck(event.Type) {
		if state, _ := strategy.LoadSessionState(ctx, event.SessionID); state != nil && state.AgentType != "" && state.AgentType != ag.Type() { //nolint:errcheck // a load failure means we can't filter; let the event reach its handler, which surfaces its own load error
			logging.Info(logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name()),
				"skipping forwarded hook for non-owning agent",
				slog.String("event", event.Type.String()),
				slog.String("session_id", event.SessionID),
				slog.String("owning_agent", string(state.AgentType)),
				slog.String("firing_agent", string(ag.Type())),
			)
			return nil
		}
	}

	// Conditional TurnStart (e.g. Antigravity's per-invocation PreInvocation):
	// drop it when a turn is already active so a mid-turn follow-up model call
	// doesn't clobber the pre-prompt baseline. A resumed turn (session idle,
	// ended, condensed, or absent) falls through and is tracked.
	if event.Type == agent.TurnStart && event.SuppressIfSessionActive {
		state, _ := strategy.LoadSessionState(ctx, event.SessionID) //nolint:errcheck // a load failure means treat as no active session and let TurnStart proceed
		if shouldSuppressConditionalTurnStart(event, state) {
			logging.Info(logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name()),
				"dropping conditional TurnStart for active session (follow-up invocation)",
				slog.String("session_id", event.SessionID))
			return nil
		}
	}

	switch event.Type {
	case agent.SessionStart:
		return handleLifecycleSessionStart(ctx, ag, event)
	case agent.TurnStart:
		return handleLifecycleTurnStart(ctx, ag, event)
	case agent.TurnEnd:
		return handleLifecycleTurnEnd(ctx, ag, event)
	case agent.Compaction:
		return handleLifecycleCompaction(ctx, ag, event)
	case agent.SessionEnd:
		return handleLifecycleSessionEnd(ctx, ag, event)
	case agent.SubagentStart:
		return handleLifecycleSubagentStart(ctx, ag, event)
	case agent.SubagentEnd:
		return handleLifecycleSubagentEnd(ctx, ag, event)
	case agent.ModelUpdate:
		return handleLifecycleModelUpdate(ctx, ag, event)
	case agent.ToolUse:
		return handleLifecycleToolUse(ctx, ag, event)
	default:
		return fmt.Errorf("unknown lifecycle event type: %d", event.Type)
	}
}

// retiredDenyRuleWarning is appended to the session-start banner for a repo
// whose agent permission config still carries the retired metadata deny rule.
// It reports and points at the fix; it does not repair. See the call site below
// for why nothing on the hook path writes that file.
//
// Deliberately short: it shares the banner with the agent-help pointer and any
// concurrent-session count.
const retiredDenyRuleWarning = "\n  A retired Entire permission rule in this repo is causing repeated" +
	"\n  approval prompts. Run 'entire doctor' to remove it."

// missingHooksWarning is appended to the Claude Code session-start banner
// when the repo's Entire hooks lack one this CLI needs, so whatever a newer
// CLI added hooks for silently records nothing. Like retiredDenyRuleWarning,
// it reports and points at the fix; it never rewrites the tracked config.
// The fix is doctor, which offers to add them: the user already set up Claude
// Code, so telling them to add it again reads as setup they have done.
const missingHooksWarning = "\n  Entire's Claude Code hooks in this repo are missing hooks this CLI needs," +
	"\n  so some activity isn't recorded. Run 'entire doctor' to add them."

// missingHooksBannerSuffix returns missingHooksWarning when it applies to ag.
// Only agents that implement agent.RequiredHooksReporter (Claude Code), and
// only that missing-required-hook check: the rest of
// CheckHookConfig (commands or timeouts an install would rewrite) and the
// exact-match checks of OpenCode, Pi and Copilot also fire when a teammate's
// newer CLI wrote the config, and would tell them to downgrade it. Those
// stay with `entire status` and `entire doctor`.
func missingHooksBannerSuffix(ctx context.Context, ag agent.Agent) string {
	reporter, ok := agent.AsRequiredHooksReporter(ag)
	if !ok || !reporter.MissingRequiredHooks(ctx) {
		return ""
	}
	return missingHooksWarning
}

// sessionIntentHookMissing reports whether ag's hooks in this repo lack the
// one that catches the session intent echo, so an intent the agent states is
// not sent live. Checkpoints still record it from the transcript. Only
// agent.RequiredHooksReporter agents (Claude Code) can tell. inSession is true
// in the agent's own hooks; see RequiredHooksReporter.
func sessionIntentHookMissing(ctx context.Context, ag agent.Agent, inSession bool) bool {
	reporter, ok := agent.AsRequiredHooksReporter(ag)
	return ok && reporter.MissingSessionIntentHook(ctx, inSession)
}

// handleLifecycleSessionStart handles session start: shows banner, checks concurrent sessions,
// fires state machine transition.
func handleLifecycleSessionStart(ctx context.Context, ag agent.Agent, event *agent.Event) error {
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())
	logging.Info(logCtx, "session-start",
		slog.String("event", event.Type.String()),
		slog.String("session_id", event.SessionID),
		slog.String("session_ref", event.SessionRef),
		slog.String("model", event.Model),
	)

	if event.SessionID == "" {
		return fmt.Errorf("no session_id in %s event", event.Type)
	}
	if err := validation.ValidateSessionID(event.SessionID); err != nil {
		return fmt.Errorf("invalid %s event: %w", event.Type, err)
	}

	// Claim the session for this agent. First-writer-wins: subsequent agents
	// firing SessionStart for the same session ID are no-ops. Used by
	// InitializeSession (TurnStart) and the dispatcher skip in
	// DispatchLifecycleEvent for cross-agent disambiguation when Cursor IDE
	// forwards hooks to both .cursor/hooks.json and .claude/settings.json.
	if _, hintErr := strategy.StoreAgentTypeHint(ctx, event.SessionID, ag.Type()); hintErr != nil {
		logging.Warn(logCtx, "failed to store agent hint on session start",
			slog.String("error", hintErr.Error()))
	}

	// Resolve scope before the TurnStart prompt path.
	discoveryCtx, discoveryCancel := context.WithTimeout(ctx, trailEnablementScopeDiscoveryTimeout)
	scope, scopeErr := currentTrailEnablementScope(discoveryCtx)
	discoveryCancel()
	if scopeErr != nil {
		logging.Debug(logCtx, "trails enablement refresh skipped",
			slog.String("error", scopeErr.Error()))
	} else {
		if hintErr := saveTrailEnablementScopeHint(ctx, event.SessionID, scope); hintErr != nil {
			logging.Debug(logCtx, "failed to cache trails scope hint",
				slog.String("error", hintErr.Error()))
		}
		refreshCtx, refreshCancel := context.WithTimeout(ctx, trailEnablementSessionStartRefreshTimeout)
		if refreshErr := refreshTrailsEnabledCacheIfStaleForScope(refreshCtx, scope); refreshErr != nil {
			logging.Debug(logCtx, "trails enablement refresh skipped",
				slog.String("error", refreshErr.Error()))
		}
		refreshCancel()
	}

	// Build informational message — warn early if repo has no commits yet,
	// since checkpoints require at least one commit to work.
	message := sessionStartMessage(ag.Name(), false)
	if repo, err := strategy.OpenRepository(ctx); err == nil {
		defer repo.Close()
		if strategy.IsEmptyRepository(repo) {
			message = sessionStartMessage(ag.Name(), true)
		}
	}

	// Check for concurrent sessions and append count if any
	_, countSessionsSpan := perf.Start(ctx, "count_active_sessions")
	strat := GetStrategy(ctx)
	if count, err := strat.CountOtherActiveSessionsWithCheckpoints(ctx, event.SessionID); err == nil && count > 0 {
		if ag.Name() == agent.AgentNameCodex {
			message += fmt.Sprintf(" %d other active conversation(s) in this workspace will also be included. Use 'entire status' for more information.", count)
		} else {
			message += fmt.Sprintf("\n  %d other active conversation(s) in this workspace will also be included.\n  Use 'entire status' for more information.", count)
		}
	}
	countSessionsSpan.End()

	// Codex-only: append a bounded, read-only discovery or trust warning.
	if ag.Name() == agent.AgentNameCodex {
		if warning := codexSessionStartNotice(ctx, ag); warning != "" {
			message += " " + warning
		}
	}

	// A repo enabled by an older CLI still carries the retired metadata deny
	// rule, which makes ordinary commands need manual approval (see
	// agent.MetadataDenyRule). Report it here and nowhere else on the hook path:
	// the agent's settings file is normally tracked in git, so a hook that
	// repaired it would dirty the worktree unprompted and could land the edit in
	// the user's next checkpoint commit. `entire doctor` does the removal,
	// because that is the user asking. Read-only, once per session, and only for
	// the two agents whose config can hold the rule at all.
	if agent.HasRetiredMetadataDenyRule(ctx, ag) {
		message += retiredDenyRuleWarning
	}

	// Output informational message if the agent supports hook responses.
	// Claude Code reads JSON from stdout; agents that don't implement
	// HookResponseWriter silently skip (avoids raw JSON in their terminal).
	//
	// Banner display is gated by ClaimSessionStartBanner — separate from the
	// agent-ownership claim above. If the ownership winner can't write banners
	// (Cursor), we'd suppress the banner entirely on a Cursor+Claude race;
	// the banner marker is only claimed inside this branch so a non-writer
	// winner can't consume the user's only banner.
	_, hookResponseSpan := perf.Start(ctx, "write_hook_response")
	// Apply any agent-supplied ResponseMessage override, then append the
	// agent-help banner pointer so it survives the override — banner-only agents
	// (Factory Droid) have no other in-session channel for it.
	message = finalizeSessionStartBanner(message, event.ResponseMessage, ag.Name())
	if writer, ok := agent.AsHookResponseWriter(ag); ok {
		bannerFirst, bErr := strategy.ClaimSessionStartBanner(ctx, event.SessionID)
		if bErr != nil {
			// Better to duplicate the banner than to suppress the only one.
			logging.Warn(logCtx, "failed to claim session start banner marker",
				slog.String("error", bErr.Error()))
			bannerFirst = true
		}
		if bannerFirst {
			// Checked only for a banner that is shown: it reads the agent's
			// settings file, which resume/compact/clear SessionStarts would
			// throw away. Appended after any agent-help pointer, which only
			// Factory AI Droid gets, so for Claude Code it ends the banner.
			message += globalEnableBannerSuffix(ctx, ag.Name())
			message += missingHooksBannerSuffix(ctx, ag)
			message += unreadableUserSettingsBannerSuffix(ctx, ag.Name())
			message += sessionIntentBannerSuffix(ctx, ag, event.SessionID)
			message += overlapCheckBannerSuffix(ctx, ag, event.SessionID)
			if err := writeSessionStartResponse(ctx, ag, writer, message); err != nil {
				hookResponseSpan.RecordError(err)
				hookResponseSpan.End()
				return fmt.Errorf("failed to write hook response: %w", err)
			}
		}
	}
	hookResponseSpan.End()

	startOverlapCheckFetch(ctx, ag, event.SessionID)

	// Store model hint if the agent provided model info on SessionStart
	if event.Model != "" {
		if err := strategy.StoreModelHint(ctx, event.SessionID, event.Model); err != nil {
			logging.Warn(logCtx, "failed to store model hint on session start",
				slog.String("error", err.Error()))
		}
	}

	// Fire EventSessionStart for the current session (if state exists).
	// SessionStart can fire before InitializeSession creates the state file,
	// so ErrStateNotFound is the normal first-session path — only warn on
	// genuinely unexpected errors, matching the rest of this file.
	var appendedSkillEvents []agent.SkillEvent
	mutErr := strategy.MutateSessionStateOnSaved(ctx, event.SessionID, func(state *strategy.SessionState) error {
		if state.AdoptedIntoWorktreePath != "" {
			logging.Info(logCtx, "skipping adopted-away source session start",
				slog.String("adopted_into_worktree", state.AdoptedIntoWorktreePath))
			return strategy.ErrMutationSkip
		}
		appendedSkillEvents = persistEventMetadataToState(event, state)
		if transErr := strategy.TransitionAndLog(ctx, state, session.EventSessionStart, session.TransitionContext{}, session.NoOpActionHandler{}); transErr != nil {
			logging.Warn(logCtx, "session start transition failed",
				slog.String("error", transErr.Error()))
		}
		return nil
	}, func() {
		strategy.EmitSkillInvocationTelemetry(ctx, appendedSkillEvents)
	})
	if mutErr != nil && !errors.Is(mutErr, strategy.ErrStateNotFound) {
		logging.Warn(logCtx, "failed to update session state on start",
			slog.String("error", mutErr.Error()))
	}

	checkOtherSessionsOnStart(ctx, event.SessionID)

	return nil
}

// checkOtherSessionsOnStart lists the repository's session states once for the
// session-start checks that read every session. Best effort: a failure never
// fails the hook.
func checkOtherSessionsOnStart(ctx context.Context, startingSessionID string) {
	states, err := strategy.ListSessionStates(ctx)
	if err != nil {
		logging.Warn(logging.WithComponent(ctx, "lifecycle"), "skipping session checks on start", slog.String("error", err.Error()))
		return
	}
	// Opportunistic self-heal: if any session in this repo is a zombie
	// (agent died without a stop hook, or ended >24h ago without condensing),
	// or this worktree's daily temp sweep is due, spawn one detached sweep. Detached, so the hook's timeout
	// budget is untouched; see runSessionSweep for the safety contract.
	maybeSpawnSessionSweep(ctx, states)
	resendOverdueSessionIntentEnds(ctx, states, startingSessionID)
}

// codexSessionStartNotice is the Codex SessionStart warning: a project hook
// discovery or trust problem, else user-level hooks awaiting approval.
func codexSessionStartNotice(ctx context.Context, ag agent.Agent) string {
	if warning := codexSessionStartWarning(inspectCodexSessionStartHookIssue(ctx)); warning != "" {
		return warning
	}
	return userLevelHookSessionStartWarning(ctx, ag)
}

// initializeTurnSession starts the session's turn for this prompt and
// reports the started turn and whether it repeats one already handled: a second Entire install
// (user-level beside project hooks) fired for it, and the first turn-start
// does the rest. Any other failure is logged; it must not block the prompt.
func initializeTurnSession(ctx, logCtx context.Context, strat *strategy.ManualCommitStrategy, ag agent.Agent, event *agent.Event) (strategy.StartedTurn, bool) {
	started, err := strat.InitializeSessionForPrompt(ctx, event.SessionID, ag.Type(), event.SessionRef, event.Prompt, event.Model, event.TurnID,
		turnStartMayRepeat(ctx, ag, event))
	if errors.Is(err, strategy.ErrDuplicateTurnStart) {
		logging.Info(logCtx, "skipping repeated turn-start for a prompt already handled",
			slog.String("session_id", event.SessionID))
		return strategy.StartedTurn{}, true
	}
	if err != nil {
		logging.Warn(logCtx, "failed to initialize session state",
			slog.String("error", err.Error()))
	}
	return started, false
}

// turnStartMayRepeat reports whether this turn-start may be a second Entire
// install firing for a prompt already handled, so a repeat is skipped: a
// user-level hook, or an agent that sends a turn ID to tell prompts apart.
// An agent.PromptRepeatReporter answers for itself: for Claude Code only
// user-level hooks from before --scope (which never step aside) beside a
// project UserPromptSubmit command that differs from them can fire twice;
// otherwise the same prompt again (say, after a missed Stop) is the
// developer's.
func turnStartMayRepeat(ctx context.Context, ag agent.Agent, event *agent.Event) bool {
	if reporter, ok := agent.AsPromptRepeatReporter(ag); ok {
		return reporter.PromptHookMayFireTwice(ctx)
	}
	return event.TurnID != "" || isUserScopeHook(ctx)
}

// globalEnableBannerLines tell the developer, in the session that is about to
// install Entire's git hooks, that a broad rule (label: global enable or a
// folder rule) is the only reason.
func globalEnableBannerLines(label string) []string {
	return []string{
		"Entire is recording this repository (" + label + "). Run `entire disable` here to stop.",
		"It installs its git hooks here, and its session checkpoints are pushed with your git pushes.",
	}
}

// broadRuleLabel names the broad rule a repository is on through without the
// developer's claim, from RepoRule's source: "global enable", or the folder
// rule's key. Empty when the developer claimed it (or it is off).
func broadRuleLabel(s *EntireSettings) string {
	if !s.Enabled || !s.UnclaimedByDeveloper() {
		return ""
	}
	if rule := s.RepoRule(); rule.Source == settings.RuleFolder {
		return fmt.Sprintf("folder rule %q", tuiutil.SanitizeDisplayText(rule.Key))
	}
	return "global enable"
}

// globalEnableBannerSuffix is the SessionStart banner addition for a
// repository on only through global enable whose git hooks are not installed
// yet: the first prompt installs them. The user flag is checked first, since
// it needs no git subprocess and settles every developer without global enable.
func globalEnableBannerSuffix(ctx context.Context, agentName types.AgentName) string {
	if !settings.UserTierEnablesEverywhere(ctx) || strategy.IsGitHookInstalled(ctx) {
		return ""
	}
	s, err := LoadEntireSettings(ctx)
	if err != nil {
		return ""
	}
	label := broadRuleLabel(s)
	if label == "" {
		return ""
	}
	return bannerSuffix(agentName, globalEnableBannerLines(label)...)
}

// sessionIntentBannerLines tell people session intent is on and how to turn it
// off for themselves.
var sessionIntentBannerLines = []string{
	"Session intent is on: your agent keeps a one-line goal for this session that people who can see this repo's sessions can read.",
	"To turn it off for yourself: entire configure --session-intent=false (add --global for every repo)",
}

// sessionIntentBannerSuffix says session intent is on, for sessions that are
// asked for one: only context injectors get the request, and only in normal
// sessions. When the repo's hooks cannot catch the intent echo, checkpoints
// still record the intent but nothing sends it live, so it adds a line saying
// so; missingHooksWarning names the fix.
func sessionIntentBannerSuffix(ctx context.Context, ag agent.Agent, sessionID string) string {
	if _, ok := agent.AsContextInjector(ag); !ok || !settings.IsSessionIntentEnabled(ctx) {
		return ""
	}
	if !isNormalSessionAtStart(ctx, ag, sessionID) {
		return ""
	}
	if sessionIntentHookMissing(ctx, ag, true) {
		return bannerSuffix(ag.Name(), append(slices.Clone(sessionIntentBannerLines),
			"Teammates won't see it live in 'entire session intents' until the missing hooks are added.")...)
	}
	return bannerSuffix(ag.Name(), sessionIntentBannerLines...)
}

// overlapCheckBannerLines tell people the overlap check is on and how to turn
// it off for themselves.
var overlapCheckBannerLines = []string{
	"Overlap check is on: before planning, your agent reads other sessions' intents in this repo and stops if one looks like the same work.",
	"To turn it off for yourself: entire configure --overlap-check=false",
}

// overlapCheckBannerSuffix says the overlap check is on, for the sessions
// that get it. Its gate must stay the one startOverlapCheckFetch uses: the
// check can stop a session, so it must never run without this notice.
func overlapCheckBannerSuffix(ctx context.Context, ag agent.Agent, sessionID string) string {
	if !overlapCheckAgent(ag) || !settings.IsOverlapCheckEnabled(ctx) {
		return ""
	}
	if !isNormalSessionAtStart(ctx, ag, sessionID) {
		return ""
	}
	return bannerSuffix(ag.Name(), overlapCheckBannerLines...)
}

// isNormalSessionAtStart reports whether TurnStart will treat this session as
// a normal one rather than a review or investigation. TurnStart records the
// kind by adopting launch env vars (adoptReviewEnv, adoptInvestigateEnv), so
// a session not yet recorded is checked by running that adoption on a copy,
// against the commit TurnStart will compare: the recorded base commit, or
// HEAD for a session with no state yet. An unreadable state counts as not
// normal, so the banner errs toward silence.
func isNormalSessionAtStart(ctx context.Context, ag agent.Agent, sessionID string) bool {
	state, err := strategy.LoadSessionState(ctx, sessionID)
	if err != nil {
		return false
	}
	return isNormalSessionStateAtStart(ctx, ag, state)
}

// isNormalSessionStateAtStart is isNormalSessionAtStart for a state already
// loaded; nil is a session with no state yet.
func isNormalSessionStateAtStart(ctx context.Context, ag agent.Agent, state *strategy.SessionState) bool {
	probe := &session.State{}
	if state != nil {
		if state.Kind != "" {
			return false
		}
		probe.BaseCommit = state.BaseCommit
	} else {
		probe.BaseCommit = headCommitHash(ctx)
	}
	adoptReviewEnv(ctx, probe, string(ag.Name()))
	adoptInvestigateEnv(ctx, probe, string(ag.Name()))
	return probe.Kind == ""
}

// headCommitHash returns the current HEAD commit, or "" when there is none.
func headCommitHash(ctx context.Context) string {
	repo, err := gitrepo.OpenCurrent(ctx)
	if err != nil {
		return ""
	}
	head, err := repo.Head()
	if err != nil {
		return ""
	}
	return head.Hash().String()
}

// bannerSuffix formats lines to end a SessionStart banner: indented lines,
// or one line for Codex, which shows its banner as a single line.
func bannerSuffix(agentName types.AgentName, lines ...string) string {
	if agentName == agent.AgentNameCodex {
		return " " + strings.Join(lines, " ")
	}
	return "\n  " + strings.Join(lines, "\n  ")
}

// reportGlobalEnableGitHookInstall says so on stderr when the git hooks this
// TurnStart just installed are there only because of global enable. Never
// stdout: some agents read TurnStart stdout as context. Claude Code hides a
// successful hook's stderr, so the SessionStart banner and this log line are
// what reach its users.
func reportGlobalEnableGitHookInstall(ctx context.Context) {
	if !onOnlyByGlobal(ctx) {
		return
	}
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	fmt.Fprintf(os.Stderr, "[entire] Installed Entire's git hooks in %s because global enable is on; run 'entire disable' here to stop.\n",
		tuiutil.SanitizeDisplayText(root))
	logging.Info(ctx, "global enable: installed git hooks in a repository enabled only through it",
		slog.String("worktree", root))
}

// ensureTurnStartSetup runs TurnStart's strategy setup, which installs the git
// hooks when they are missing, and reports an install that only global enable
// asked for. A failure is logged: it must not block the prompt.
//
// A repository on only through global enable whose hooks directory is a
// tracked folder in the worktree (core.hooksPath=.githooks) or shared beyond it
// (a global core.hooksPath) is left alone: installing would edit files the
// repository shares, or hook every repository on the machine. A one-line notice, shown
// once per clone, says how to install them instead.
func ensureTurnStartSetup(ctx, logCtx context.Context) {
	mayInstall := !globalOnlyWithSharedHooksDir(ctx)
	installed, err := strategy.EnsureSetupReport(ctx, mayInstall)
	if err != nil {
		logging.Warn(logCtx, "failed to ensure strategy setup",
			slog.String("error", err.Error()))
		return
	}
	if installed {
		reportGlobalEnableGitHookInstall(logCtx)
	}
	if !mayInstall && !strategy.IsGitHookInstalled(ctx) && strategy.ClaimTrackedHooksNotice(ctx) {
		where := "keeps its hooks in a tracked folder"
		if !strategy.HooksDirInWorktree(ctx) {
			where = "uses a hooks directory outside it (core.hooksPath), shared beyond this repository"
		}
		fmt.Fprintf(os.Stderr, "[entire] Git hooks not installed: this repository %s. Run `entire enable` here to install them.\n", where)
		logging.Info(logCtx, "global enable: left git hooks uninstalled in a hooks directory outside the git directory")
	}
}

// globalOnlyWithSharedHooksDir reports a repository on only through global
// enable whose active hooks directory lies outside its git directory: tracked
// in its working tree, or shared beyond it (a global core.hooksPath that
// every repository runs, and that `disable --global` would not clean up).
func globalOnlyWithSharedHooksDir(ctx context.Context) bool {
	return onOnlyByGlobal(ctx) && strategy.HooksDirOutsideGitDir(ctx)
}

// onOnlyByGlobal reports a repository on only through global enable or a
// folder rule: the user never claimed it (see settings.UnclaimedByDeveloper; a committed
// `enabled: true` does not count). A settings read error counts as false.
func onOnlyByGlobal(ctx context.Context) bool {
	s, err := LoadEntireSettings(ctx)
	return err == nil && s.UnclaimedByDeveloper()
}

// skipsUntrackedGlobalOnlySession reports an event that must leave a repository
// on only through global enable untouched: one from a session this repository
// has no state for, other than the SessionStart and TurnStart that begin
// tracking it. Such a session started elsewhere (outside any repository, or in
// another one) and its agent moved here, so its later hooks (a Stop after the
// agent ran `cd`) fire in this repository. Writing its transcript and prompt
// under .entire would leave an untracked session's content in a working tree
// the user never enabled. A repository enabled with `entire enable` keeps the
// existing behaviour, where such a turn end still records the session.
func skipsUntrackedGlobalOnlySession(ctx context.Context, event *agent.Event) bool {
	if event.Type == agent.SessionStart || event.Type == agent.TurnStart || !onOnlyByGlobal(ctx) {
		return false
	}
	if event.SessionID == "" {
		return true
	}
	state, err := strategy.LoadSessionState(ctx, event.SessionID)
	return err == nil && state == nil
}

func sessionStartMessage(agentName types.AgentName, emptyRepo bool) string {
	if agentName == agent.AgentNameCodex {
		if emptyRepo {
			return "Entire CLI found no commits yet — checkpoints will activate after your first commit."
		}
		return "Entire CLI will link this conversation to your next commit."
	}

	if emptyRepo {
		return "\n\nEntire CLI found no commits yet — checkpoints will activate after your first commit."
	}
	return "\n\nEntire CLI will link this conversation to your next commit."
}

// agentHelpBannerSuffix returns the SessionStart banner suffix that points an
// agent at `entire agent-help`. It targets Factory AI Droid, which is banner-only
// — no model-context injection and no agent-help skill file — so the SessionStart
// banner is its sole in-session channel for the pointer. Every other agent gets
// the pointer via context injection (Claude/Codex/OpenCode/Pi), a skill
// file (Claude/Codex), or the passive `entire status` surface
// (Cursor/Copilot), so this returns "" for them to avoid a duplicate pointer.
func agentHelpBannerSuffix(agentName types.AgentName) string {
	if agentName == agent.AgentNameFactoryAIDroid {
		return fmt.Sprintf("\n  Run `%s` to see entire's commands and flags.", agentHelpCommand)
	}
	return ""
}

// finalizeSessionStartBanner applies an agent-supplied ResponseMessage override
// (if any) and THEN appends the agent-help banner pointer, so the pointer
// survives even when the agent supplies its own banner text. Order matters: a
// ResponseMessage override replaces the assembled message wholesale, so the
// pointer must be appended after it, not before.
func finalizeSessionStartBanner(message, responseMessage string, agentName types.AgentName) string {
	if responseMessage != "" {
		message = responseMessage
	}
	return message + agentHelpBannerSuffix(agentName)
}

// handleLifecycleModelUpdate persists the model name for the current session.
//
// If the session state file already exists (the model report arrives after
// TurnStart), the model is written directly to state.ModelName — no hint
// file needed. Otherwise falls back to StoreModelHint for cross-process
// persistence (see its doc comment for the full rationale).
func handleLifecycleModelUpdate(ctx context.Context, ag agent.Agent, event *agent.Event) error {
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())
	logging.Info(logCtx, "model-update",
		slog.String("session_id", event.SessionID),
		slog.String("model", event.Model),
	)

	if event.SessionID == "" || event.Model == "" {
		return nil
	}

	// Prefer writing directly to session state when it exists
	mutErr := strategy.MutateSessionState(ctx, event.SessionID, func(state *strategy.SessionState) error {
		state.ModelName = event.Model
		return nil
	})
	if mutErr == nil {
		return nil
	}
	if !errors.Is(mutErr, strategy.ErrStateNotFound) {
		logging.Warn(logCtx, "failed to update session state with model",
			slog.String("error", mutErr.Error()))
		return nil
	}

	// State doesn't exist yet — use hint file (see StoreModelHint doc)
	if err := strategy.StoreModelHint(ctx, event.SessionID, event.Model); err != nil {
		logging.Warn(logCtx, "failed to store model hint",
			slog.String("error", err.Error()))
	}

	return nil
}

// handleLifecycleToolUse merges files reported by a per-tool-use hook into
// the session's FilesTouched. Lightweight by design: no SaveStep — just
// enough so PostCommit's carry-forward decision sees an accurate file list
// mid-turn. It also records a session intent the call stated, and since any
// tool call shows the session is still running, starts a session intent send
// when one is due.
func handleLifecycleToolUse(ctx context.Context, ag agent.Agent, event *agent.Event) error {
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())

	if event.SessionID == "" {
		return nil
	}
	if err := validation.ValidateSessionID(event.SessionID); err != nil {
		return fmt.Errorf("invalid %s event: %w", event.Type, err)
	}
	if event.EndsSessionIntent {
		markSessionIntentEnded(ctx, event.SessionID)
		return nil
	}
	if event.SessionIntent != "" {
		recordSessionIntent(ctx, event.SessionID, event.SessionIntent)
	}
	sendSessionIntentIfDue(ctx, event.SessionID)

	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		// Outside a repo or repo missing — nothing to track. Don't fail the hook.
		logging.Debug(logCtx, "tool-use: no worktree root, skipping",
			slog.String("session_id", event.SessionID),
			slog.String("error", err.Error()),
		)
		return nil
	}

	modified := normalizeToolUsePaths(event.ModifiedFiles, event.CWD, repoRoot)
	added := normalizeToolUsePaths(event.NewFiles, event.CWD, repoRoot)
	deleted := normalizeToolUsePaths(event.DeletedFiles, event.CWD, repoRoot)

	modified, added, deleted = strategy.FilterTrackableChanges(ctx, repoRoot, modified, added, deleted)
	if len(modified) == 0 && len(added) == 0 && len(deleted) == 0 {
		return nil
	}

	logging.Debug(logCtx, "tool-use: recording files touched",
		slog.String("session_id", event.SessionID),
		slog.Int("modified", len(modified)),
		slog.Int("added", len(added)),
		slog.Int("deleted", len(deleted)),
	)

	if err := strategy.RecordFilesTouched(ctx, event.SessionID, modified, added, deleted); err != nil {
		logging.Warn(logCtx, "tool-use: failed to record files touched",
			slog.String("session_id", event.SessionID),
			slog.String("error", err.Error()),
		)
	}
	return nil
}

// normalizeToolUsePaths converts hook-payload paths to repo-root-relative form.
// Codex apply_patch envelopes carry cwd-relative paths, so we join them against
// eventCWD before FilterAndNormalizePaths rewrites against repoRoot.
func normalizeToolUsePaths(files []string, eventCWD, repoRoot string) []string {
	if len(files) == 0 {
		return nil
	}
	resolved := make([]string, 0, len(files))
	for _, f := range files {
		if f == "" {
			continue
		}
		if filepath.IsAbs(f) || eventCWD == "" {
			resolved = append(resolved, f)
			continue
		}
		resolved = append(resolved, filepath.Join(eventCWD, f))
	}
	return FilterAndNormalizePaths(resolved, repoRoot)
}

// entireContextInjection is the one-time, model-facing pointer Entire injects
// on the first turn of a session. It points at `entire agent-help` for the full
// flag/subcommand surface — fetched on demand so that surface never goes stale
// here as it grows — and adds only what an agent must know even if it never
// drills in: commits auto-capture checkpoints, and setup/destructive commands
// need the user's go-ahead. It also names the auto-detected repo (from the
// already-loaded session scope, no IO). Kept terse: it costs context-window
// tokens on the first turn of every session.
//
// The base text goes out in every session; the trails paragraph only where
// trails are enabled for the repo. Either part can be omitted: trails
// enablement may be decided on a later turn than the base injection (see
// contextInjectionPointerText), and then only the trails paragraph is sent.
//
// Deliberately NOT here: per-task command recommendations. An earlier revision
// urged `entire why <file>:<line>` and `entire checkpoint search` "before large
// edits". A census of 963 agent transcripts on a heavy-use machine found zero
// invocations of either against 25 calls to the agent-help pointer above, so the
// recommendation only ever cost tokens. It also mis-framed a
// sometimes-appropriate query as an always-do step. Which commands suit a given
// task is agent-help's job, where it is pulled on demand and grouped by who
// should initiate the command (see agentHelpAudience); this string carries only
// invariants that hold on every turn of every session.
func entireContextInjection(scope trailEnablementScope, base, trails bool) string {
	var b strings.Builder
	if base {
		b.WriteString(contextInjectionEnabledLine(scope))
		b.WriteString(" Run `entire agent-help` to see what entire does and which subcommand fits, then `entire agent-help <command>` for its exact, current flags. ")
	}
	if trails {
		b.WriteString("A Trail is a project-level work item that can contain multiple changes from different repositories and branches. ")
		b.WriteString("Inside a checkout, `entire trail` infers the repository. Outside one, pass `--project <forge>/<owner>`, plus `--repo` and `--branch` when needed. ")
		b.WriteString("If it's unclear whether work belongs on an existing trail or a new one, ask the user. Keep the trail's intent current with `entire trail update --intent`. ")
		b.WriteString("When referencing a trail or change, include its full URL. ")
		b.WriteString("Post feedback on a trail as findings (`entire trail finding`), never as trail comments; comments are for people. ")
	}
	if base {
		b.WriteString("Commits capture the AI session as a checkpoint automatically; only create checkpoints manually when the user asks. ")
		b.WriteString("If a setup or destructive command (enable, disable, clean, auth) is needed, always ask the user before running it.")
	}
	return strings.TrimSpace(b.String())
}

// sessionIntentInjection asks the agent to keep its session intent current.
// The intent describes the whole session, the topic its prompts add up to, not
// the latest prompt's task: models otherwise restate each prompt ("Explain git
// rebase", "Commit the script"), which says nothing about what the session is
// for. With session_intent on it goes out on every prompt of a normal session,
// because the topic can shift on any prompt and compaction can drop an earlier
// copy; every copy stays in the transcript, so the text is kept short. The echo
// rides along with the model's first other tool call, so it adds no model
// round trip of its own; a turn with no other tool call (a question answered in
// prose) still runs it alone, or that turn's intent is lost. Its shape must stay what the transcript converters
// recognize (transcriptlib.SessionIntentFromCommand): one echo of the marked
// line, run by itself, with no quotes, expansions or backslashes in the goal.
const sessionIntentInjection = "Entire session intent: keep one line saying what this whole session is working toward, not what this prompt asks. " +
	"If none is recorded yet, or the direction changed or widened, run `echo \"" +
	transcriptlib.SessionIntentMarker + " <session goal>\"` as a separate tool call, never chained: in the same step as your first other tool call, or by itself if you call no other tool. " +
	"Fold a new direction into the earlier goal. " +
	"Follow-ups, fixes, tests, reviews and commits need no new intent. " +
	"Plain words only (no quotes, backticks, $ or backslashes), at most 200 chars, no secrets, and do not mention it in your reply."

// contextInjectionText joins the parts of one turn's injection.
func contextInjectionText(scope trailEnablementScope, base, trails, intent bool) string {
	text := entireContextInjection(scope, base, trails)
	if !intent {
		return text
	}
	if text == "" {
		return sessionIntentInjection
	}
	return text + " " + sessionIntentInjection
}

// contextInjectionEnabledLine opens the base text and names the auto-detected
// repo, or omits it when the scope is missing or unsafe to embed.
func contextInjectionEnabledLine(scope trailEnablementScope) string {
	repo := ""
	if scope.Forge != "" && scope.Owner != "" && scope.Repo != "" {
		repo = trailEnablementRepoKey(scope.Forge, scope.Owner, scope.Repo)
	}
	// Mirror agentHelpRepoBlock's defense-in-depth: this string is injected raw
	// into the agent's model context (no escaping), so a repo key carrying control
	// characters (e.g. an <sessionID>.trail-scope.json cache written by a pre-fix
	// binary, or tampered) degrades to the generic message rather than reaching
	// that sink.
	if repo != "" && strings.IndexFunc(repo, unicode.IsControl) < 0 {
		return "Entire is enabled for this repo (`" + repo + "`, auto-detected from the git origin remote)."
	}
	return "Entire is enabled for this repo."
}

// emitContextInjection writes ag's native context-injection payload to stdout
// when ag injects at event.Type. A hook writes one payload, so everything
// injected on a turn goes out together, the turn anchor first:
//
//   - The turn anchor (agent.FormatTurnAnchor) goes out on every turn of every
//     session, including review and investigate sessions, for agents that
//     store injected context in their transcript. It carries the TurnID of
//     the turn that is starting (turn), so a later reader can place this turn
//     in the session log; no anchor is sent when this turn start recorded no
//     turn ID.
//   - Entire's pointer text goes out once per normal session, and with
//     session_intent on the session intent request joins every turn of a
//     normal session (see contextInjectionPointerText).
//   - With the overlap check on, the other sessions' intents fetched at
//     session start go out once per normal session, on the first turn that
//     finds them (see overlapCheckInjection).
//
// Best-effort: an injection failure never fails the hook.
func emitContextInjection(ctx context.Context, ag agent.Agent, event *agent.Event, turn strategy.StartedTurn) {
	injector, ok := agent.AsContextInjector(ag)
	if !ok || injector.InjectionEvent() != event.Type || event.SessionID == "" {
		return
	}
	logCtx := injectionLogCtx(ctx, ag)

	text := joinContextInjection(
		turnAnchorText(logCtx, ag, event.SessionID, turn),
		contextInjectionPointerText(ctx, ag, event.SessionID),
		overlapCheckInjection(ctx, ag, event.SessionID),
	)
	if text == "" {
		return
	}
	payload, err := injector.RenderContextInjection(agent.ContextInjection{Text: text})
	if err != nil {
		logging.Warn(logCtx, "failed to render context injection",
			slog.String("error", err.Error()))
		return
	}
	if len(payload) == 0 {
		return
	}
	if _, err := os.Stdout.Write(payload); err != nil {
		logging.Warn(logCtx, "failed to write context injection",
			slog.String("error", err.Error()))
	}
}

// injectionLogCtx is the logging context for one agent's context injection.
func injectionLogCtx(ctx context.Context, ag agent.Agent) context.Context {
	return logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())
}

// joinContextInjection combines a turn's injected parts into one text, in
// order and separated by a blank line, leaving out empty parts, and returns ""
// when there is nothing to inject.
func joinContextInjection(parts ...string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(parts), func(p string) bool { return p == "" }), "\n\n")
}

// turnAnchorText returns the anchor for the turn that is starting, or "" when
// none should be sent: the agent does not store injected context, this turn
// start recorded no turn ID (stale state would tag this turn with the previous
// turn's ID), or the session belongs to another agent (a forwarded hook, such
// as Cursor running Claude Code's hooks, must not label its session as Claude
// Code's).
func turnAnchorText(logCtx context.Context, ag agent.Agent, sessionID string, turn strategy.StartedTurn) string {
	if !agent.StoresTurnAnchors(ag) {
		return ""
	}
	if turn.TurnID == "" {
		logging.Debug(logCtx, "no turn ID recorded for this turn; skipping turn anchor")
		return ""
	}
	if turn.AgentType != "" && turn.AgentType != ag.Type() {
		logging.Debug(logCtx, "session owned by another agent; skipping turn anchor",
			slog.String("owner", string(turn.AgentType)))
		return ""
	}
	anchor, err := agent.FormatTurnAnchor(ag.Name(), sessionID, turn.TurnID)
	if err != nil {
		logging.Warn(logCtx, "failed to format turn anchor",
			slog.String("error", err.Error()))
		return ""
	}
	return anchor
}

// contextInjectionPointerText returns Entire's pointer text to inject on this
// turn, or "" when none is due. The base text goes out on the first normal turn
// of every session; the trails paragraph joins it once the clone-local cache
// says trails are enabled for the repo, which may be a later turn (the
// SessionStart refresh is detached). With session_intent on, the session intent
// request joins every turn of a normal session, even when the repo's hooks
// cannot catch the intent echo: checkpoints still record it from the transcript.
// Review/investigate sessions get none. The decision is persisted before the
// text is returned, so a failed save leaves a later turn free to retry rather
// than injecting twice.
func contextInjectionPointerText(ctx context.Context, ag agent.Agent, sessionID string) string {
	logCtx := injectionLogCtx(ctx, ag)
	// A missing hint (no usable origin) still gets the base text; it just never
	// decides trails. Unknown cache leaves the trails decision retryable.
	scope, scopeOK, scopeErr := loadTrailEnablementScopeHint(ctx, sessionID)
	if scopeErr != nil {
		logging.Warn(logCtx, "failed to load trails scope hint",
			slog.String("error", scopeErr.Error()))
		return ""
	}
	var injectBase, injectTrails, normalSession bool
	mutErr := strategy.MutateSessionState(ctx, sessionID, func(state *strategy.SessionState) error {
		// Review/investigate sessions are task-specific and don't need the
		// pointer; skip without marking anything so normal sessions keep the
		// usual first-turn behavior.
		if state.Kind != "" {
			return strategy.ErrMutationSkip
		}
		normalSession = true
		// A session that decided trails before the base text existed already
		// got its one injection.
		injectBase = !state.ContextInjectionBaseDone && !state.ContextInjectionDecided
		trailsDecided := state.ContextInjectionDecided
		if !trailsDecided && scopeOK {
			if decision := cachedTrailsEnablementForScope(ctx, scope, time.Now()); decision != trailEnablementCacheUnknown {
				trailsDecided = true
				injectTrails = decision == trailEnablementCacheEnabled
			}
		}
		if !injectBase && trailsDecided == state.ContextInjectionDecided {
			return strategy.ErrMutationSkip
		}
		state.ContextInjectionBaseDone = true
		state.ContextInjectionDecided = trailsDecided
		return nil
	})
	if mutErr != nil && !errors.Is(mutErr, strategy.ErrStateNotFound) {
		logging.Warn(logCtx, "failed to record context injection decision",
			slog.String("error", mutErr.Error()))
	}
	// Only inject after the state mutation was persisted. A skipped mutation
	// leaves both flags false; a failed save leaves a later turn free to retry.
	// The intent request needs no state, only a normal session.
	if mutErr != nil {
		return ""
	}
	return contextInjectionText(scope, injectBase, injectTrails, normalSession && settings.IsSessionIntentEnabled(ctx))
}

// overlapCheckInjection returns the overlap check text to inject on this turn,
// or "" when none is due. The cache the session-start fetch wrote is handed
// over once per normal session, on the first turn that finds it: the fetch is
// detached, so that may be a later turn than the first. The decision is
// persisted before the text is returned, so a failed save leaves a later turn
// free to retry rather than injecting twice. Once decided, the cache is
// removed: it holds other people's text and has no further use. With the
// check turned off since the fetch, the cache is removed unread, so turning it
// back on later never hands over a stale list.
//
// Never log the cache's content.
func overlapCheckInjection(ctx context.Context, ag agent.Agent, sessionID string) string {
	if !overlapCheckAgent(ag) {
		return ""
	}
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "session-intent-overlap"), ag.Name())
	s, err := settings.Load(ctx)
	if err != nil || !s.IsOverlapCheckEnabled() {
		if err := strategy.RemoveOverlapCheckCache(ctx, sessionID); err != nil {
			logging.Debug(logCtx, "overlap check cache not removed with the check off",
				slog.String("session_id", sessionID), slog.String("error", err.Error()))
		}
		return ""
	}
	var cache overlapCheckCache
	// A nil error does not prove a save (ErrMutationSkip), so only the
	// on-saved effect may say the decision was persisted.
	saved := false
	mutErr := strategy.MutateSessionStateOnSaved(ctx, sessionID, func(state *strategy.SessionState) error {
		if state.Kind != "" || state.OverlapCheckDone {
			return strategy.ErrMutationSkip
		}
		loaded, found := readOverlapCheckCache(logCtx, sessionID)
		if !found {
			return strategy.ErrMutationSkip
		}
		cache = loaded
		state.OverlapCheckDone = true
		return nil
	}, func() { saved = true })
	if mutErr != nil && !errors.Is(mutErr, strategy.ErrStateNotFound) {
		logging.Warn(logCtx, "failed to record overlap check decision",
			slog.String("session_id", sessionID), slog.String("error", mutErr.Error()))
	}
	if !saved {
		return ""
	}
	if err := strategy.RemoveOverlapCheckCache(ctx, sessionID); err != nil {
		logging.Debug(logCtx, "overlap check cache not removed after hand-over",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
	if cache.Failed {
		return ""
	}
	return overlapCheckInjectionText(cache.Rows, time.Now(), s.OverlapCheckMaxSessionsValue())
}

// turnStartSessionLockWait bounds how long the TurnStart hook waits for the
// per-session state lock. TurnStart fires before the agent runs and must stay
// cheap; its session-state work is best-effort and repaired on the next turn or
// at turn-end. Without a bound, TurnStart blocks on the previous turn's
// still-running checkpoint condensation (which holds the same lock while it
// rewrites the multi-MB transcript), stalling the user's prompt for ~30s. A
// short wait still wins the lock in the common uncontended/brief-contention
// case while degrading gracefully under pathological contention.
const turnStartSessionLockWait = 2 * time.Second

func handleLifecycleTurnStart(ctx context.Context, ag agent.Agent, event *agent.Event) error {
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())
	logging.Info(logCtx, "turn-start",
		slog.String("event", event.Type.String()),
		slog.String("session_id", event.SessionID),
		slog.String("session_ref", event.SessionRef),
		slog.String("model", event.Model),
	)

	sessionID := event.SessionID
	if sessionID == "" {
		return fmt.Errorf("no session_id in %s event", event.Type)
	}
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return fmt.Errorf("invalid %s event: %w", event.Type, err)
	}

	// Bound every session-state lock acquisition on the TurnStart path so a
	// background lock holder can't stall the user's prompt (see the const doc).
	ctx = strategy.WithSessionLockWait(ctx, turnStartSessionLockWait)
	defer maybeSendSessionIntent(ctx, sessionID, true)

	// Fill model from hint file if the agent didn't provide it on this hook
	if event.Model == "" {
		if hint := strategy.LoadModelHint(ctx, sessionID); hint != "" {
			event.Model = hint
			logging.Debug(logCtx, "loaded model from hint file",
				slog.String("model", hint))
		}
	}

	// EnsureEntireGitignore can append to the tracked .entire/.gitignore, so run
	// it before CapturePrePromptState: the snapshot should describe the tree the
	// agent starts from, not one setup is about to change.
	_, setupSpan := perf.Start(ctx, "ensure_setup")
	ensureTurnStartSetup(ctx, logCtx)
	setupSpan.End()

	// Capture pre-prompt state (including transcript position via TranscriptAnalyzer)
	_, captureSpan := perf.Start(ctx, "capture_pre_prompt_state")
	if err := CapturePrePromptState(ctx, ag, sessionID, event.SessionRef); err != nil {
		captureSpan.RecordError(err)
		captureSpan.End()
		return err
	}
	captureSpan.End()

	// Initialize session (setup already ran above, before the first status read)
	_, initSpan := perf.Start(ctx, "init_session")
	strat := GetStrategy(ctx)
	startedTurn, repeated := initializeTurnSession(ctx, logCtx, strat, ag, event)
	if repeated {
		initSpan.End()
		return nil
	}
	// Commits this agent makes in other repositories find the session
	// through this pointer (global enable only).
	strategy.RecordCrossRepoOwner(ctx, sessionID)

	// Append prompt to prompt.txt on filesystem so it's available for
	// mid-turn commits and condensation. After InitializeSessionForPrompt, so
	// a repeated turn-start does not append the prompt twice. It goes to the session's home
	// worktree, where its other prompts are (see OpenSessionEntireDir).
	// Prompts are separated by "\n\n---\n\n" to support multiple turns.
	if event.Prompt != "" {
		sessionName := sessionMetadataName(sessionID)
		if root, rootErr := strategy.OpenSessionEntireDir(ctx, sessionID); rootErr == nil {
			if mkErr := osroot.MkdirAllNoSymlink(root, sessionName, 0o750); mkErr == nil {
				promptName := sessionName + "/" + paths.PromptFileName
				existing, readErr := entiredir.ReadFile(root, promptName)
				var content string
				if readErr == nil && len(existing) > 0 {
					content = string(existing) + "\n\n---\n\n" + event.Prompt
				} else {
					content = event.Prompt
				}
				if writeErr := entiredir.WriteFile(root, promptName, []byte(content), 0o600); writeErr != nil {
					logging.Warn(logCtx, "failed to write prompt.txt",
						slog.String("error", writeErr.Error()))
				}
			}
		}
	}

	// Best-effort: adopt ENTIRE_REVIEW_* / ENTIRE_INVESTIGATE_* env vars set
	// by `entire review` / `entire investigate` on the spawned agent process.
	// Each agent process has its own env, so there is no file race across
	// worktrees. Errors in load/save must not fail the turn.
	//
	// Review adoption runs first; if both env families are somehow set, review
	// wins. Production strips ENTIRE_REVIEW_* in AppendInvestigateEnv before
	// spawning each per-turn investigate agent process so this conflict cannot
	// happen for fresh investigate spawns. Both functions short-circuit on
	// state.Kind != "" to keep the conflict harmless if it ever arises.
	var appendedSkillEvents []agent.SkillEvent
	// The telemetry effect is handed to the mutator rather than run here: it
	// must follow a durable write and must run outside the session gate
	// (settings load and a process spawn would otherwise extend the lock hold).
	mutErr := strategy.MutateSessionStateOnSaved(ctx, sessionID, func(state *strategy.SessionState) error {
		before := *state
		// Slice fields share their backing array under struct copy. If
		// adoptReviewEnv ever mutates ReviewSkills in place, the diff check
		// below would silently miss it. Clone to keep the comparison honest.
		before.ReviewSkills = slices.Clone(state.ReviewSkills)
		adoptReviewEnv(logCtx, state, string(ag.Name()))
		adoptInvestigateEnv(logCtx, state, string(ag.Name()))
		adoptRemoteSessionEnv(logCtx, state, ag.Type(), sessionID)

		skillEventSource := *event
		// Record a skill event for a leading "/<command>" in the raw prompt. Only
		// once ownership is known — TurnStart bypasses the owner filter so
		// InitializeSession can repair it — and never overriding native adapter events.
		if state.AgentType == "" || state.AgentType == ag.Type() {
			skillEventSource.SkillEvents = agent.AppendPromptSlashCommandSkillEvent(
				skillEventSource.SkillEvents,
				string(ag.Name()),
				event.Prompt,
				event.Timestamp,
			)
		}
		appendedSkillEvents = appendEventSkillEventsToState(&skillEventSource, state)
		refusalChanged := applyTranscriptRefusal(ag, event, state)
		if !refusalChanged &&
			state.Kind == before.Kind &&
			state.ReviewPrompt == before.ReviewPrompt &&
			slices.Equal(state.ReviewSkills, before.ReviewSkills) &&
			state.InvestigateRunID == before.InvestigateRunID &&
			state.InvestigateTopic == before.InvestigateTopic &&
			(state.RemoteSession == nil) == (before.RemoteSession == nil) &&
			len(appendedSkillEvents) == 0 {
			return strategy.ErrMutationSkip
		}
		return nil
	}, func() {
		strategy.EmitSkillInvocationTelemetry(ctx, appendedSkillEvents)
	})
	if mutErr != nil && !errors.Is(mutErr, strategy.ErrStateNotFound) {
		logging.Warn(logCtx, "failed to save session state after review/investigate env adoption",
			slog.String("error", mutErr.Error()))
	}
	initSpan.End()

	// Inject the turn anchor (every turn) and Entire's pointer text (once per
	// session) for agents whose transport supports it at TurnStart.
	emitContextInjection(ctx, ag, event, startedTurn)

	return nil
}

// handleLifecycleTurnEnd handles turn end: validates transcript, extracts metadata,
// detects file changes, saves step + checkpoint, transitions phase.
//
//nolint:maintidx // high complexity due to sequential orchestration of 8 steps (validation, extraction, file detection, filtering, token calc, step save, phase transition, cleanup) - splitting would obscure the flow
func handleLifecycleTurnEnd(ctx context.Context, ag agent.Agent, event *agent.Event) error {
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())
	logging.Info(logCtx, "turn-end",
		slog.String("event", event.Type.String()),
		slog.String("session_id", event.SessionID),
		slog.String("session_ref", event.SessionRef),
		slog.String("model", event.Model),
	)

	sessionID := event.SessionID
	if sessionID == "" {
		sessionID = unknownSessionID
	}
	defer maybeSendSessionIntent(ctx, sessionID, false)

	// Fill model from hint file if the agent didn't provide it on this hook
	if event.Model == "" && sessionID != unknownSessionID {
		if hint := strategy.LoadModelHint(ctx, sessionID); hint != "" {
			event.Model = hint
			logging.Debug(logCtx, "loaded model from hint file",
				slog.String("model", hint))
		}
	}

	transcriptRef := event.SessionRef
	if transcriptRef == "" && !event.TranscriptRefused {
		endTurnWithoutTranscript(ctx, ag, event, sessionID)
		return nil
	}
	recordTranscriptRefusal(ctx, ag, event)

	_, prepareSpan := perf.Start(ctx, "prepare_and_validate_transcript")
	if err := prepareTurnTranscript(ctx, logCtx, ag, transcriptRef); err != nil {
		prepareSpan.RecordError(err)
		prepareSpan.End()
		return err
	}

	// Early check: bail out quickly if the repo has no commits yet.
	// Return nil (not an error) so the hook exits 0 — agents treat non-zero
	// exit codes as hook failures. The user was already warned at session start.
	if repo, err := strategy.OpenRepository(ctx); err == nil {
		defer repo.Close()
		if strategy.IsEmptyRepository(repo) {
			prepareSpan.End()
			logging.Info(logCtx, "skipping checkpoint - will activate after first commit")
			return nil
		}
	}
	prepareSpan.End()

	// An agent launched in one worktree fires its hooks there even when it
	// edits another by absolute path. Those edits are recorded against the
	// worktree they are in (strategy.SplitEditsByWorktree), so a commit there
	// links them; the hook's own worktree is handled below as always.
	hookRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return fmt.Errorf("failed to get worktree root: %w", err)
	}
	var elsewhere map[string][]string
	if sessionID != unknownSessionID {
		elsewhere = uncommittedEditsElsewhere(ctx, strategy.SplitEditsByWorktree(ctx, hookRoot, turnEditedPaths(logCtx, ag, transcriptRef, sessionID)))
	}

	// Create session metadata directory
	_, copySpan := perf.Start(ctx, "copy_transcript")
	// sessionDir is the repo-relative path that ends up in commit trailers and
	// in the checkpoint tree; sessionName is the same directory addressed from
	// the .entire root, which is what every read and write below uses.
	sessionDir := paths.SessionMetadataDirFromSessionID(sessionID)
	sessionName := sessionMetadataName(sessionID)
	// The session's home worktree holds its stored copy, even when this turn
	// ended in another worktree (see strategy.OpenSessionEntireDir).
	entireRoot, err := strategy.OpenSessionEntireDir(ctx, sessionID)
	if err != nil {
		copySpan.RecordError(err)
		copySpan.End()
		return fmt.Errorf("failed to open %s: %w", paths.EntireDir, err)
	}
	if err := osroot.MkdirAllNoSymlink(entireRoot, sessionName, 0o750); err != nil {
		copySpan.RecordError(err)
		copySpan.End()
		return fmt.Errorf("failed to create session directory: %w", err)
	}
	// Before this turn's write adds its own temp: a previous turn's hook that
	// was killed mid-write left a full-size copy here that nothing else reaps.
	strategy.RemoveStaleSessionTemps(ctx, entireRoot, sessionID)

	transcriptData, err := storeTurnTranscript(logCtx, ag, entireRoot, sessionName, transcriptRef)
	if err != nil {
		copySpan.RecordError(err)
		copySpan.End()
		return err
	}
	copySpan.End()

	// Load pre-prompt state (captured on TurnStart)
	_, extractSpan := perf.Start(ctx, "extract_metadata")
	preState, err := LoadPrePromptState(ctx, sessionID)
	if err != nil {
		logging.Warn(logCtx, "failed to load pre-prompt state",
			slog.String("error", err.Error()))
	}

	// Determine transcript offset
	transcriptOffset := resolveTranscriptOffset(ctx, preState, sessionID)

	// Backfill prompt.txt from transcript when prompt data is missing.
	// This handles agents whose exec mode doesn't fire UserPromptSubmit (e.g., Factory AI
	// Droid). The transcript is the source of truth — if ExtractPrompts returns nothing,
	// there genuinely were no prompts. We track whether backfill occurred so we can
	// update session state after SaveStep (which may reinitialize state).
	var backfilledPrompt string
	promptName := sessionName + "/" + paths.PromptFileName
	existingPrompt, readPromptErr := entiredir.ReadFile(entireRoot, promptName)
	if readPromptErr != nil && !errors.Is(readPromptErr, fs.ErrNotExist) {
		logging.Warn(logCtx, "failed to read prompt.txt, skipping backfill",
			slog.String("error", readPromptErr.Error()))
	} else if len(existingPrompt) == 0 && !turnHasMidTurnCheckpoints(ctx, sessionID) {
		if extractor, ok := agent.AsPromptExtractor(ag); ok {
			prompts, extractErr := extractor.ExtractPrompts(transcriptRef, transcriptOffset)
			if extractErr != nil {
				logging.Warn(logCtx, "failed to extract prompts from transcript",
					slog.String("error", extractErr.Error()))
			} else if len(prompts) > 0 {
				content := strings.Join(prompts, "\n\n---\n\n")
				if writeErr := entiredir.WriteFile(entireRoot, promptName, []byte(content), 0o600); writeErr != nil {
					logging.Warn(logCtx, "failed to backfill prompt.txt from transcript",
						slog.String("error", writeErr.Error()))
				} else {
					logging.Debug(logCtx, "backfilled prompt.txt from transcript",
						slog.Int("prompt_count", len(prompts)))
					backfilledPrompt = prompts[len(prompts)-1]
				}
			}
		}
	}

	// Compute subagents directory for agents that support subagent extraction.
	subagentsDir := paths.SubagentsDir(filepath.Dir(transcriptRef), event.SessionID)

	// Extract metadata via agent interface (modified files)
	var modifiedFiles []string

	if analyzer, ok := agent.AsTranscriptAnalyzer(ag); ok {
		// Extract modified files - prefer SubagentAwareExtractor if available to include subagent files
		if subagentExtractor, subOk := agent.AsSubagentAwareExtractor(ag); subOk {
			if files, fileErr := subagentExtractor.ExtractAllModifiedFiles(transcriptData, transcriptOffset, subagentsDir); fileErr != nil {
				logging.Warn(logCtx, "failed to extract modified files (with subagents)",
					slog.String("error", fileErr.Error()))
			} else {
				modifiedFiles = files
			}
		} else {
			// Fall back to basic extraction (main transcript only)
			if files, _, fileErr := analyzer.ExtractModifiedFilesFromOffset(logCtx, transcriptRef, transcriptOffset); fileErr != nil {
				logging.Warn(logCtx, "failed to extract modified files",
					slog.String("error", fileErr.Error()))
			} else {
				modifiedFiles = files
			}
		}
	}
	extractSpan.End()

	// Generate commit message from last prompt (read from session state, set at TurnStart).
	// In exec mode, session state LastPrompt may be empty because UserPromptSubmit never fires.
	// Fall back to backfilledPrompt extracted from the transcript.
	// Single load serves both prompt retrieval and backfill.
	_, commitMsgSpan := perf.Start(ctx, "generate_commit_message")
	lastPrompt := ""
	sessionState, stateErr := strategy.LoadSessionState(ctx, sessionID)
	if stateErr == nil && sessionState != nil {
		lastPrompt = sessionState.LastPrompt
	}
	// Backfill LastPrompt so `entire status` shows the prompt even when no
	// files were modified (before the early return below).
	if lastPrompt == "" && backfilledPrompt != "" {
		lastPrompt = backfilledPrompt
		mutErr := strategy.MutateSessionState(ctx, sessionID, func(state *strategy.SessionState) error {
			if state.LastPrompt != "" {
				return strategy.ErrMutationSkip
			}
			state.LastPrompt = backfilledPrompt
			return nil
		})
		if mutErr != nil && !errors.Is(mutErr, strategy.ErrStateNotFound) {
			logging.Warn(logCtx, "failed to backfill LastPrompt in session state",
				slog.String("error", mutErr.Error()))
		}
	}
	commitMessage := generateCommitMessage(lastPrompt, ag.Type())
	logging.Debug(logCtx, "using commit message",
		slog.Int("message_length", len(commitMessage)))
	commitMsgSpan.End()

	// Get worktree root for path normalization
	_, detectSpan := perf.Start(ctx, "detect_file_changes")
	repoRoot := hookRoot

	var preUntrackedFiles []string
	if preState != nil {
		logging.Debug(logCtx, "pre-prompt state",
			slog.Int("pre_existing_untracked_files", len(preState.UntrackedFiles)))
		preUntrackedFiles = preState.PreUntrackedFiles()
	}

	// Detect file changes via git status. captureDegraded tracks whether any
	// status scan feeding this turn failed or breached its budget, so the
	// marker persisted at turn end reflects the whole turn, not just this walk.
	// A failed walk here leaves only transcript-derived files, which miss
	// shell-made changes and deletions.
	captureDegraded := preState != nil && preState.UntrackedScanSkipped
	changes, err := DetectFileChanges(ctx, preUntrackedFiles)
	if err != nil {
		captureDegraded = true
		logStatusDegrade(logCtx, "failed to compute file changes", err)
	}
	if changes != nil && preState != nil && preState.UntrackedScanSkipped {
		// The turn-start untracked scan was skipped (e.g. status-walk budget
		// breach), so there is no baseline: every untracked file in the
		// worktree would be misreported as created by this turn.
		logging.Warn(logCtx, "skipping new-file detection: pre-prompt untracked scan was skipped")
		changes.New = nil
	}
	detectSpan.End()

	// Filter and normalize all paths
	_, normalizeSpan := perf.Start(ctx, "filter_and_normalize_paths")
	relModifiedFiles := FilterAndNormalizePaths(modifiedFiles, repoRoot)
	var relNewFiles, relDeletedFiles []string
	if changes != nil {
		relNewFiles = FilterAndNormalizePaths(changes.New, repoRoot)
		relDeletedFiles = FilterAndNormalizePaths(changes.Deleted, repoRoot)

		// Merge git-status modified files as a fallback for transcript parsing.
		// Transcript parsing is the primary source for modified files, but it can miss
		// files if the agent uses an unrecognized tool or the transcript format changes.
		// Git status catches any tracked file with working-tree changes.
		relModifiedFiles = mergeUnique(relModifiedFiles, FilterAndNormalizePaths(changes.Modified, repoRoot))
	}
	// Pre-existing untracked files the turn changed: git status lists them as
	// untracked both before and after, so neither New nor Modified carries
	// them, and a shell edit leaves no trace in the transcript.
	relModifiedFiles = mergeUnique(relModifiedFiles, FilterAndNormalizePaths(preState.ChangedUntrackedFiles(repoRoot), repoRoot))

	// Filter detected changes to exclude state already committed to HEAD.
	// When an agent commits files mid-turn, those changes are condensed by
	// PostCommit and must not be re-checkpointed by SaveStep — otherwise a
	// Stop right after the commit produces an empty duplicate checkpoint
	// (observed with Antigravity, whose Stop fires after its own git commit).
	// A file is "committed" if it exists in HEAD with the same content as the
	// working tree. Only relModifiedFiles needs this: it merges
	// transcript-extracted files, which can include already-committed ones.
	// relNewFiles (untracked ⇒ never in HEAD) and relDeletedFiles (git status
	// cannot report a committed deletion) are uncommitted by construction —
	// filtering them against HEAD would wrongly drop deletions of files
	// created-then-deleted within the session (absent from HEAD) from the
	// session's record.
	relModifiedFiles = filterToUncommittedFiles(ctx, relModifiedFiles, repoRoot)
	// Drop paths no commit can carry (see strategy.FilterTrackableChanges).
	relModifiedFiles, relNewFiles, relDeletedFiles = strategy.FilterTrackableChanges(ctx, repoRoot, relModifiedFiles, relNewFiles, relDeletedFiles)
	normalizeSpan.End()

	// Codex owns an authoritative child ledger. Refresh it before the
	// no-files gate: a read-only child can finish without producing a turn-end
	// step, but its exact availability still must replace stale coverage.
	var codexInventoryUsage *agent.TokenUsage
	var codexLedgerVersion *uint64
	if ag.Type() == agent.AgentTypeCodex {
		inventoryOffset := 0
		if preState != nil {
			inventoryOffset = preState.TranscriptOffset
		}
		codexInventoryUsage, codexLedgerVersion = refreshCodexInventory(ctx, ag, sessionID, transcriptData, inventoryOffset)
	}

	// Agents that run subagents as sessions of their own (Factory AI Droid's
	// Workers) reach turn-end here for the subagent's own turn. Attribute that
	// work to the parent task invocation instead of minting a top-level session
	// checkpoint unrelated to the session the user is actually driving. This
	// runs before the no-changes gate: a read-only Worker turn is still the
	// parent's task, and a zero-file completed record is itself a condensation
	// trigger (State.HasTaskContent), so its transcript and tokens reach the
	// parent's next checkpoint. Its usage goes on that record and the parent's
	// subagent total, never on the Worker's own session total, so it is
	// counted once.
	if link, isSubagent := resolveSubagentSessionLink(ctx, ag, transcriptRef); isSubagent {
		return saveSubagentSessionTaskStep(ctx, subagentSessionStep{
			link:          link,
			sessionID:     sessionID,
			event:         event,
			transcriptRef: transcriptRef,
			modifiedFiles: relModifiedFiles,
			newFiles:      relNewFiles,
			deletedFiles:  relDeletedFiles,
			turnUsage:     workerTurnTokenUsage(ctx, ag, event, preState, transcriptData),
			ag:            ag,
			strat:         GetStrategy(ctx),
		})
	}

	recordTurnSessionIntent(ctx, ag, sessionID, preState, transcriptData)

	// Check if there are any changes
	totalChanges := len(relModifiedFiles) + len(relNewFiles) + len(relDeletedFiles)
	if totalChanges == 0 && len(elsewhere) > 0 {
		// Nothing git can see changed here, but the turn worked in another
		// worktree and goes on to save that step. An untracked file it
		// created here earlier and has now removed is still recorded, as in
		// the branch below.
		if recErr := GetStrategy(ctx).RecordVanishedUntrackedFiles(ctx, sessionID); recErr != nil {
			logging.Warn(logCtx, "failed to record removed untracked files",
				slog.String("error", recErr.Error()))
		}
	}
	if totalChanges == 0 && len(elsewhere) == 0 {
		logging.Info(logCtx, "no files modified during session, skipping checkpoint")
		// A turn that only removed an untracked file the agent created
		// earlier changes nothing git can see; record that deletion anyway.
		if recErr := GetStrategy(ctx).RecordVanishedUntrackedFiles(ctx, sessionID); recErr != nil {
			logging.Warn(logCtx, "failed to record removed untracked files",
				slog.String("error", recErr.Error()))
		}
		recordCaptureDegraded(ctx, sessionID, captureDegraded)
		// SaveStep is skipped, but the turn's tokens must still be recorded,
		// resolved and accounted exactly as SaveStep would. Otherwise the
		// session total misses the turn, and so does the next checkpoint for
		// agents whose transcript carries no usage (Cursor's stop payload,
		// Antigravity's out-of-band pipe). An Antigravity turn that commits ALL
		// its work mid-turn (its normal flow) lands here with a clean tree.
		// The tokens are applied by the turn-end transition itself, so a
		// repeated or concurrent Stop for the same turn adds nothing.
		turnUsage := turnTokenUsageWithoutLedger(ctx, ag, event, sessionID, preState, transcriptData, subagentsDir, codexInventoryUsage)
		transitionSessionTurnEnd(ctx, sessionID, ag.Type(), event, &checkpointlessTurnUsage{usage: turnUsage, ledgerVersion: codexLedgerVersion})
		if cleanupErr := CleanupPrePromptState(ctx, sessionID); cleanupErr != nil {
			logging.Warn(logCtx, "failed to cleanup pre-prompt state",
				slog.String("error", cleanupErr.Error()))
		}
		return nil
	}

	// Log file changes
	logFileChanges(ctx, relModifiedFiles, relNewFiles, relDeletedFiles)

	// Get git author
	author, err := GetGitAuthor(ctx)
	if err != nil {
		return fmt.Errorf("failed to get git author: %w", err)
	}

	// Get strategy and agent type
	strat := GetStrategy(ctx)
	agentType := ag.Type()

	// Get transcript position/identifier from pre-prompt state
	var transcriptIdentifierAtStart string
	var transcriptLinesAtStart int
	if preState != nil {
		transcriptIdentifierAtStart = preState.LastTranscriptIdentifier
		transcriptLinesAtStart = preState.TranscriptOffset
	}

	tokenUsage := turnTokenUsageWithoutLedger(ctx, ag, event, sessionID, preState, transcriptData, subagentsDir, codexInventoryUsage)

	// Build fully-populated step context and delegate to strategy
	stepCtx := strategy.StepContext{
		SessionID:                sessionID,
		ModifiedFiles:            relModifiedFiles,
		NewFiles:                 relNewFiles,
		DeletedFiles:             relDeletedFiles,
		MetadataDir:              sessionDir,
		CommitMessage:            commitMessage,
		TranscriptPath:           transcriptRef,
		AuthorName:               author.Name,
		AuthorEmail:              author.Email,
		AgentType:                agentType,
		StepTranscriptIdentifier: transcriptIdentifierAtStart,
		StepTranscriptStart:      transcriptLinesAtStart,
		TokenUsage:               tokenUsage,
		SubagentLedgerVersion:    codexLedgerVersion,
	}

	turn, err := saveTurnSteps(ctx, strat, stepCtx, totalChanges > 0, elsewhere)
	if err != nil {
		return err
	}
	strategy.PruneRemovedWorktrees(ctx, sessionID, hookRoot)

	// The LastPrompt backfill must come after SaveStep because SaveStep may
	// reinitialize session state, which would overwrite an earlier LastPrompt
	// update.
	if backfilledPrompt != "" {
		mutErr := strategy.MutateSessionState(ctx, sessionID, func(state *strategy.SessionState) error {
			if state.LastPrompt != "" {
				return strategy.ErrMutationSkip
			}
			state.LastPrompt = backfilledPrompt
			return nil
		})
		if mutErr != nil && !errors.Is(mutErr, strategy.ErrStateNotFound) {
			logging.Warn(logCtx, "failed to backfill LastPrompt in session state",
				slog.String("error", mutErr.Error()))
		}
	}
	recordCaptureDegraded(ctx, sessionID, captureDegraded)
	// A turn whose every step recorded nothing (its files are all gone) keeps
	// its tokens as a turn that changed no files does.
	var untakenUsage *checkpointlessTurnUsage
	if !turn.TokensRecorded && tokenUsage != nil {
		untakenUsage = &checkpointlessTurnUsage{usage: tokenUsage, ledgerVersion: codexLedgerVersion}
	}
	transitionSessionTurnEnd(ctx, sessionID, agentType, event, untakenUsage)
	if cleanupErr := CleanupPrePromptState(ctx, sessionID); cleanupErr != nil {
		logging.Warn(logCtx, "failed to cleanup pre-prompt state",
			slog.String("error", cleanupErr.Error()))
	}
	return nil
}

// prepareTurnTranscript materializes the transcript of an agent that
// implements TranscriptPreparer, then requires the file to exist. In that
// order: OpenCode's file does not exist until its PrepareTranscript exports it.
// A turn whose transcript was refused (transcriptRef "") has none to prepare.
func prepareTurnTranscript(ctx, logCtx context.Context, ag agent.Agent, transcriptRef string) error {
	if transcriptRef == "" {
		return nil
	}
	if preparer, ok := agent.AsTranscriptPreparer(ag); ok {
		if err := preparer.PrepareTranscript(ctx, transcriptRef); err != nil {
			logging.Warn(logCtx, "failed to prepare transcript",
				slog.String("error", err.Error()))
		}
	}
	if !fileExists(transcriptRef) {
		return fmt.Errorf("transcript file not found: %s", transcriptRef)
	}
	return nil
}

// storeTurnTranscript copies the turn's transcript to the session's metadata
// directory and returns the transcript as read. For a turn whose transcript was
// refused (transcriptRef "") it stores nothing, and removes a copy that an
// earlier CLI version stored of the refused file.
func storeTurnTranscript(logCtx context.Context, ag agent.Agent, entireRoot *os.Root, sessionName, transcriptRef string) ([]byte, error) {
	logFile := sessionName + "/" + paths.TranscriptFileName
	if transcriptRef == "" {
		head, err := agent.ReadStoredTranscriptHead(entireRoot, logFile)
		if err != nil || agent.CheckTranscriptFormat(ag, head) == nil {
			return nil, nil //nolint:nilerr // no readable copy, or a usable one: leave it
		}
		if err := osroot.RemoveNoSymlinks(entireRoot, logFile); err != nil {
			logging.Warn(logCtx, "failed to remove stored copy of a refused transcript",
				slog.String("error", err.Error()))
		}
		return nil, nil
	}

	transcriptData, err := ag.ReadTranscript(transcriptRef)
	if err != nil {
		return nil, fmt.Errorf("failed to read transcript: %w", err)
	}
	// Sanitize before writing: this copy is what condensation falls back to when
	// the live transcript is unreadable, and its size is the growth baseline's
	// coordinate (strategy.storedTranscriptSize). See agent.TranscriptSanitizer
	// for why order matters. The agent's own rollout is untouched.
	storedTranscript := agent.SanitizeTranscriptForStorage(ag, transcriptData)
	if err := entiredir.WriteFile(entireRoot, logFile, storedTranscript, 0o600); err != nil {
		return nil, fmt.Errorf("failed to write transcript: %w", err)
	}
	logging.Debug(logCtx, "copied transcript",
		slog.String("path", paths.EntireDir+"/"+logFile),
		slog.Int("raw_bytes", len(transcriptData)),
		slog.Int("stored_bytes", len(storedTranscript)))
	return transcriptData, nil
}

// applyTranscriptRefusal makes state match whether event's transcript was
// refused, and reports whether that changed it. A refusal also drops a path
// recorded before the agent refused the file; a usable path ends the refusal and
// takes the dropped path's place.
// Another agent's forwarded hook says nothing about the session's transcript.
func applyTranscriptRefusal(ag agent.Agent, event *agent.Event, state *strategy.SessionState) bool {
	if state.AgentType != "" && state.AgentType != ag.Type() {
		return false
	}
	switch {
	case event.TranscriptRefused:
		if state.TranscriptRefused && state.TranscriptPath == "" {
			return false
		}
		state.TranscriptRefused, state.TranscriptPath = true, ""
		return true
	case state.TranscriptRefused && event.SessionRef != "":
		state.TranscriptRefused = false
		if state.TranscriptPath == "" {
			state.TranscriptPath = event.SessionRef
		}
		return true
	default:
		return false
	}
}

// recordTranscriptRefusal records whether a turn end's transcript was refused,
// before the turn-end transition finalizes this turn's checkpoints: from no
// recorded path to a refused file, and with a transcript that became usable
// during the turn.
func recordTranscriptRefusal(ctx context.Context, ag agent.Agent, event *agent.Event) {
	if _, ok := agent.AsTranscriptFormatChecker(ag); !ok {
		return
	}
	err := strategy.MutateSessionState(ctx, event.SessionID, func(state *strategy.SessionState) error {
		if !applyTranscriptRefusal(ag, event, state) {
			return strategy.ErrMutationSkip
		}
		return nil
	})
	if err != nil && !errors.Is(err, strategy.ErrStateNotFound) {
		logging.Warn(logging.WithComponent(ctx, "lifecycle"), "failed to record refused transcript",
			slog.String("session_id", event.SessionID), slog.String("error", err.Error()))
	}
}

// saveTurnSteps saves a turn's step in the hook's worktree (when it changed
// files there), then in each other worktree the turn edited: one step, counted
// at the first worktree that records files and carrying the turn's tokens once.
// A worktree that gets no record of its own takes only the tokens, and one
// whose files are all gone records nothing, so neither counts the step for the
// worktrees after it. It returns what the turn's steps recorded between them.
func saveTurnSteps(ctx context.Context, strat *strategy.ManualCommitStrategy, stepCtx strategy.StepContext, hookChanged bool, elsewhere map[string][]string) (strategy.StepResult, error) {
	var turn strategy.StepResult
	save := func(step strategy.StepContext) error {
		step.SameTurn = turn.FilesRecorded
		if turn.TokensRecorded {
			step.TokenUsage = nil
		}
		result, err := strat.SaveTurnStep(ctx, step)
		if err != nil {
			if step.WorktreeRoot != "" {
				return fmt.Errorf("failed to save step for %s: %w", step.WorktreeRoot, err)
			}
			return fmt.Errorf("failed to save step: %w", err)
		}
		turn.FilesRecorded = turn.FilesRecorded || result.FilesRecorded
		turn.TokensRecorded = turn.TokensRecorded || result.TokensRecorded
		return nil
	}
	if hookChanged {
		if err := save(stepCtx); err != nil {
			return turn, err
		}
	}
	for _, root := range slices.Sorted(maps.Keys(elsewhere)) {
		step := stepCtx
		step.WorktreeRoot = root
		step.ModifiedFiles, step.NewFiles, step.DeletedFiles = elsewhere[root], nil, nil
		if err := save(step); err != nil {
			return turn, err
		}
	}
	return turn, nil
}

// workerTurnTokenUsage returns a detached subagent session's usage for the
// turn ending now: the hook-reported counts, its transcript from the turn's
// start offset, or else its own out-of-band total since the turn started
// (Factory AI Droid, whose Worker keeps a token total of its own that the
// parent's excludes). Its own subagents are not counted, since a task record
// holds only the subagent's own usage.
func workerTurnTokenUsage(ctx context.Context, ag agent.Agent, event *agent.Event, preState *PrePromptState, transcriptData []byte) *agent.TokenUsage {
	if event.TokenUsage != nil {
		return event.TokenUsage
	}
	turnStart := 0
	if preState != nil {
		turnStart = preState.TranscriptOffset
	}
	if usage := agent.CalculateTokenUsage(ctx, ag, transcriptData, turnStart, ""); strategy.HasTokenUsageData(usage) {
		return usage
	}
	return computeOutOfBandTokenUsage(ctx, ag, event.SessionID, event.SessionRef, preState)
}

// turnTokenUsageWithoutLedger returns resolveTurnTokenUsage, or nil when the
// session's tokens come from its token ledger, which reads the agent's running
// total itself: the per-turn usage would be computed (Claude Code: every
// subagent transcript read) only to be discarded.
func turnTokenUsageWithoutLedger(ctx context.Context, ag agent.Agent, event *agent.Event, sessionID string, preState *PrePromptState, transcriptData []byte, subagentsDir string, codexInventoryUsage *agent.TokenUsage) *agent.TokenUsage {
	if state, err := strategy.LoadSessionState(ctx, sessionID); err == nil && state != nil && state.TokenLedger.IsActive() {
		return nil
	}
	return resolveTurnTokenUsage(ctx, ag, event, sessionID, preState, transcriptData, subagentsDir, codexInventoryUsage)
}

// resolveTurnTokenUsage returns the token usage of the turn ending now.
// Hook-provided counts (e.g., Cursor's stop hook, which is the only
// authoritative source for Cursor sessions because the JSONL transcript has no
// usage fields) take precedence; otherwise fall back to Codex's child ledger,
// then to transcript-based computation from the turn's start offset (preferring
// SubagentAwareExtractor to include subagent tokens), and last to the
// out-of-band source: Antigravity exposes token usage only via its
// title/statusline pipe (captured by the title-tee shim), never in the
// transcript, so its delta is the current cumulative totals minus the
// TurnStart baseline stored in PrePromptState. Factory AI Droid is the same
// shape: its transcript carries no usage, and its running total lives in the
// session's .settings.json. Only one source is used, so a turn is never
// counted twice.
func resolveTurnTokenUsage(ctx context.Context, ag agent.Agent, event *agent.Event, sessionID string, preState *PrePromptState, transcriptData []byte, subagentsDir string, codexInventoryUsage *agent.TokenUsage) *agent.TokenUsage {
	if event.TokenUsage != nil {
		return event.TokenUsage
	}
	if codexInventoryUsage != nil {
		return codexInventoryUsage
	}
	turnStart := 0
	if preState != nil {
		turnStart = preState.TranscriptOffset
	}
	usage := agent.CalculateTokenUsage(ctx, ag, transcriptData, turnStart, subagentsDir)
	if strategy.HasTokenUsageData(usage) {
		return usage
	}
	// A transcript without usage reports zeros rather than nil, so an empty
	// result also falls through to the out-of-band source.
	if oob := computeOutOfBandTokenUsage(ctx, ag, sessionID, event.SessionRef, preState); oob != nil {
		return oob
	}
	return usage
}

// endTurnWithoutTranscript ends a turn whose event carries no transcript path.
// Runtimes that import Claude-format hooks but cannot supply one (e.g. agents
// that only export their own format after the hook returns) have nothing to
// condense, so this warns instead of failing the hook every turn end. A
// specified-but-missing path is still an error in handleLifecycleTurnEnd.
//
// The turn still ends: without the transition the session stays ACTIVE for
// good, and commit hooks treat an ACTIVE session's commits as its work.
func endTurnWithoutTranscript(ctx context.Context, ag agent.Agent, event *agent.Event, sessionID string) {
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())
	logging.Warn(logCtx, "turn-end without transcript path: ending turn, nothing to condense",
		slog.String("session_id", sessionID))
	var turnUsage *checkpointlessTurnUsage
	if event.TokenUsage != nil {
		turnUsage = &checkpointlessTurnUsage{usage: event.TokenUsage}
	}
	transitionSessionTurnEnd(ctx, sessionID, ag.Type(), event, turnUsage)
	if err := CleanupPrePromptState(ctx, sessionID); err != nil {
		logging.Warn(logCtx, "failed to cleanup pre-prompt state",
			slog.String("error", err.Error()))
	}
}

// handleLifecycleCompaction handles context compaction: saves current progress
// but stays in ACTIVE phase (unlike TurnEnd which transitions to IDLE).
// Also resets the transcript offset since the transcript may be truncated.
func handleLifecycleCompaction(ctx context.Context, ag agent.Agent, event *agent.Event) error {
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())
	logging.Info(logCtx, "compaction",
		slog.String("event", event.Type.String()),
		slog.String("session_id", event.SessionID),
	)

	// Fire EventCompaction to trigger ActionCondenseIfFilesTouched (stays in ACTIVE)
	var appendedSkillEvents []agent.SkillEvent
	mutErr := strategy.MutateSessionStateOnSaved(ctx, event.SessionID, func(state *strategy.SessionState) error {
		appendedSkillEvents = persistEventMetadataToState(event, state)
		if transErr := strategy.TransitionAndLog(ctx, state, session.EventCompaction, session.TransitionContext{}, session.NoOpActionHandler{}); transErr != nil {
			logging.Warn(logCtx, "compaction transition failed",
				slog.String("error", transErr.Error()))
		}
		return nil
	}, func() {
		strategy.EmitSkillInvocationTelemetry(ctx, appendedSkillEvents)
	})
	if mutErr != nil && !errors.Is(mutErr, strategy.ErrStateNotFound) {
		logging.Warn(logCtx, "failed to save session state after compaction",
			slog.String("error", mutErr.Error()))
	}

	logging.Info(logCtx, "context compaction detected")
	return nil
}

// handleLifecycleSessionEnd handles session end: marks the session as ended.
func handleLifecycleSessionEnd(ctx context.Context, ag agent.Agent, event *agent.Event) error {
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())
	logging.Info(logCtx, "session-end",
		slog.String("event", event.Type.String()),
		slog.String("session_id", event.SessionID),
	)

	if event.SessionID == "" {
		return nil // No session to update
	}
	// markSessionEnded records the intent's end in the save that ends the
	// session. A host that kills this hook, as Codex does, may stop it before
	// that save, so the end is recorded ahead too. The deferred call covers an
	// end whose save failed.
	if _, killsHook := agent.AsSessionEndBudgeter(ag); killsHook {
		markSessionIntentEnded(ctx, event.SessionID)
	}
	defer markSessionIntentEnded(ctx, event.SessionID)

	// Note: We intentionally don't clean up cached transcripts here.
	// Post-session commits (carry-forward in ENDED phase) may still need
	// the transcript to extract file changes. Cleanup is handled by
	// `entire clean` or when the session state is fully removed.

	// Finalize any background subagent still in flight BEFORE endSessionNow:
	// endSessionNow marks the session ended and immediately runs the eager
	// condense, which materializes whatever records are completed by then.
	// Completing after it would leave records nothing then condenses — the
	// zombie class handleSubagentStopFinal's late-arrival guard exists to
	// prevent. See completeLiveTaskRecords.
	// NOTE: this runs ahead of the session-end condense deadline
	// (sessionEndCondenseDeadline) that budget-capped agents get; Claude Code
	// sets no budget, and for agents that do, bounding the final captures
	// against the same deadline is a known follow-up.
	if ag.Type() == agent.AgentTypeCodex {
		// Persist the cheap end transition before any potentially large rollout
		// reads. If the host kills this hook, the session must not remain ACTIVE.
		ended, err := markSessionEnded(ctx, event, event.SessionID, nil, endedNow)
		if err != nil {
			return fmt.Errorf("mark codex session ended: %w", err)
		}
		if !ended {
			return nil
		}
		deadline := sessionEndCondenseDeadline(ag)
		if !deadline.IsZero() {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
		}
		// Only child evidence is persisted here; rereading the parent is unused.
		_, _ = refreshCodexInventory(ctx, ag, event.SessionID, nil, 0)
		finalizeCodexObservedAtSessionEnd(ctx, event.SessionID)
		completeLiveTaskRecords(ctx, ag, event.SessionID, event.SessionRef)
		pruneRemovedWorktreesAtEnd(ctx, event.SessionID)
		condenseEndedSession(ctx, event.SessionID, deadline)
		return nil
	}

	endSubagentSessionTurn(ctx, ag, event)
	completeLiveTaskRecords(ctx, ag, event.SessionID, event.SessionRef)
	pruneRemovedWorktreesAtEnd(ctx, event.SessionID)

	if _, err := endSessionNow(ctx, event, event.SessionID, nil, sessionEndCondenseDeadline(ag), endedNow); err != nil {
		logging.Warn(logCtx, "failed to mark session ended",
			slog.String("error", err.Error()))
	}

	return nil
}

// endSubagentSessionTurn ends a subagent session's still-active turn before
// the session itself ends. A Droid Worker running in the background fires
// SessionEnd without a Stop, and only its turn end records its work on the
// parent's task and finalizes its turn's checkpoints.
func endSubagentSessionTurn(ctx context.Context, ag agent.Agent, event *agent.Event) {
	if event.SessionRef == "" {
		return
	}
	if _, isSubagent := resolveSubagentSessionLink(ctx, ag, event.SessionRef); !isSubagent {
		return
	}
	logCtx := logging.WithComponent(ctx, "lifecycle")
	state, err := strategy.LoadSessionState(ctx, event.SessionID)
	if err != nil {
		logging.Warn(logCtx, "failed to load subagent session state",
			slog.String("session_id", event.SessionID),
			slog.String("error", err.Error()))
		return
	}
	if state == nil || !state.Phase.IsActive() {
		return
	}
	turnEnd := *event
	turnEnd.Type = agent.TurnEnd
	if err := handleLifecycleTurnEnd(ctx, ag, &turnEnd); err != nil {
		logging.Warn(logCtx, "failed to end subagent session turn",
			slog.String("session_id", event.SessionID),
			slog.String("error", err.Error()))
	}
}

// pruneRemovedWorktreesAtEnd drops the ending session's records of worktrees
// removed since its last turn end, which pruned them last: no turn end follows
// to do it, and those records would keep the ended session pending for ever.
func pruneRemovedWorktreesAtEnd(ctx context.Context, sessionID string) {
	hookRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	strategy.PruneRemovedWorktrees(ctx, sessionID, hookRoot)
}

// finalizeCodexObservedAtSessionEnd closes every observed turn of a VERIFIED
// child that did not have a matching terminal record in the same rollout
// analysis. This deliberately iterates the inventory rather than live task
// records: a follow-up can be hidden behind a completed-but-unmaterialized
// record.
//
// A child whose rollout this session never resolved is skipped, because
// completing its record here is unrecoverable: it hides the record from the
// completeLiveTaskRecords sweep that runs next — whose independent
// ResolveAgentTranscriptPath attempt and analyzer pass are a genuinely
// different resolution path — and condensation then writes a path-free
// "unavailable" reason and drops the record (removeCompletedTaskRecords), with
// no later hook to reconcile it. Left pending, the record stays live, so the
// sweep retries it now and each later condensation re-materializes it.
func finalizeCodexObservedAtSessionEnd(ctx context.Context, sessionID string) {
	if err := strategy.MutateSessionState(ctx, sessionID, func(state *strategy.SessionState) error {
		for _, entry := range state.SubagentInventory {
			// refreshCodexInventory records this path only after loading the
			// rollout and matching session_meta.id to AgentID, so it is the
			// only evidence here that the child was ever read. Its absence
			// covers every way resolution can fail — an unreadable or absent
			// rollout, a fallback scan that timed out or breached its budget,
			// an extraction that never ran at all.
			if entry.ResolvedTranscriptPath == "" {
				continue
			}
			for _, turnID := range entry.ObservedTurnIDs {
				if !state.FinalizeSubagentTurn(entry.AgentID, turnID) {
					continue
				}
				for i := range state.TaskRecords {
					record := &state.TaskRecords[i]
					if record.AgentID != entry.AgentID {
						continue
					}
					if record.CompletedAt.IsZero() {
						record.CompletedAt = time.Now()
					}
					// Carry the verified path into the durable task record so
					// condensation can still materialize the transcript even
					// though this fallback has no exact terminal file/token
					// snapshot.
					record.DeclaredTranscriptPath = entry.ResolvedTranscriptPath
					// No new snapshot exists here. Preserve evidence captured for earlier turns.
					break
				}
			}
		}
		return nil
	}); err != nil && !errors.Is(err, strategy.ErrStateNotFound) {
		logging.Debug(ctx, "failed to finalize codex turns at session end", slog.String("error", err.Error()))
	}
}

// refreshCodexInventoriesBeforeCondense reconciles the Codex child ledgers of
// the sessions PostCommit is about to condense (registered with
// strategy.SetBeforeCondense), so their child task records are stored
// completed, with files and tokens. Codex's subagent-stop is provisional, and
// otherwise only the parent's turn end or session end reads the child
// rollouts: a parent that waits for a child and commits before its own turn
// ends would store the child's record as still in flight. It reports whether
// it refreshed anything.
func refreshCodexInventoriesBeforeCondense(ctx context.Context, sessions []*strategy.SessionState) bool {
	candidates := codexRefreshCandidates(sessions)
	if len(candidates) == 0 {
		return false
	}
	ag, err := agent.GetByAgentType(agent.AgentTypeCodex)
	if err != nil {
		logging.Debug(ctx, "codex inventory refresh skipped: codex agent unavailable",
			slog.String("error", err.Error()))
		return false
	}
	for _, state := range candidates {
		// The refresh only stores child evidence and subagent counters, so the
		// parent's offset does not matter. Child completion needs only the
		// child rollouts, so an unreadable parent still refreshes, as session
		// end does with no parent at all.
		var parent []byte
		if state.TranscriptPath != "" {
			if parent, err = ag.ReadTranscript(state.TranscriptPath); err != nil {
				logging.Debug(ctx, "codex inventory refresh: parent transcript unreadable",
					slog.String("session_id", state.SessionID),
					slog.String("error", err.Error()))
				parent = nil
			}
		}
		refreshCodexInventory(ctx, ag, state.SessionID, parent, 0)
	}
	return true
}

// codexRefreshCandidates returns the Codex sessions with in-flight task
// records that have not ended: the only ones a refresh can change. (Session
// end already ran it for ended ones.)
func codexRefreshCandidates(sessions []*strategy.SessionState) []*strategy.SessionState {
	var candidates []*strategy.SessionState
	for _, state := range sessions {
		if state == nil || state.AgentType != agent.AgentTypeCodex || len(state.LiveTaskRecords()) == 0 {
			continue
		}
		if state.Phase == session.PhaseEnded || state.EndedAt != nil {
			continue
		}
		candidates = append(candidates, state)
	}
	return candidates
}

// refreshCodexInventory snapshots the durable child ledger, performs the
// potentially slow filesystem analysis outside its lock, then applies only
// path enrichment and terminal evidence if no new child observation raced it.
// It never manufactures an exact-empty result for an unknown/legacy ledger.
func refreshCodexInventory(ctx context.Context, ag agent.Agent, sessionID string, parent []byte, fromOffset int) (*agent.TokenUsage, *uint64) {
	state, err := strategy.LoadSessionState(ctx, sessionID)
	if err != nil || state == nil || state.SubagentInventoryComplete == nil {
		return nil, nil
	}
	refs := strategy.SubagentReferences(state)
	version := state.SubagentLedgerVersion
	extraction, ok := agent.ExtractWithSubagentInventory(ctx, ag, parent, fromOffset, refs, state.AgentHome)
	if !ok {
		return nil, &version
	}

	usage := types.WithClearedSubagentTokens(extraction.TokenUsage, false)
	if err := strategy.MutateSessionState(ctx, sessionID, func(current *strategy.SessionState) error {
		if current.SubagentLedgerVersion != version {
			return strategy.ErrMutationSkip
		}
		usage = extraction.TokenUsage
		if current.SubagentInventoryComplete == nil || !*current.SubagentInventoryComplete {
			// A legacy/partial inventory may still provide main transcript evidence,
			// but cannot truthfully claim full child coverage.
			usage = types.WithClearedSubagentTokens(usage, false)
		}
		for _, child := range extraction.Children {
			childFiles, _, _ := strategy.FilterTrackableChanges(ctx, current.WorktreePath, FilterAndNormalizePaths(child.ModifiedFiles, current.WorktreePath), nil, nil)
			current.UpdateSubagentTranscriptPaths(child.AgentID, "", child.ResolvedPath)
			for _, turnID := range child.TerminalTurnIDs {
				if !current.FinalizeSubagentTurn(child.AgentID, turnID) {
					continue
				}
				for i := range current.TaskRecords {
					record := &current.TaskRecords[i]
					if record.AgentID != child.AgentID {
						continue
					}
					if record.CompletedAt.IsZero() {
						record.CompletedAt = time.Now()
					}
					record.Files = childFiles
					record.DeclaredTranscriptPath = child.ResolvedPath
					// nil is evidence too: a newer terminal snapshot without exact
					// usage must clear, never preserve, an earlier total.
					record.TokenUsage = child.TokenUsage
					strategy.MergeUnhashedFilesTouched(current, childFiles)
					break
				}
			}
		}
		// This is also the no-file refresh path: retain the latest exact child
		// snapshot (including authoritative empty or unavailable) without
		// creating a checkpoint step or changing main-agent counters.
		if usage != nil {
			if current.TokenUsage == nil {
				current.TokenUsage = &agent.TokenUsage{}
			}
			current.TokenUsage.SubagentTokens = usage.SubagentTokens
			if usage.SubagentTokensComplete != nil {
				complete := *usage.SubagentTokensComplete
				current.TokenUsage.SubagentTokensComplete = &complete
			}
		}
		return nil
	}); err != nil && !errors.Is(err, strategy.ErrStateNotFound) {
		logging.Debug(ctx, "failed to persist codex inventory evidence", slog.String("error", err.Error()))
	}
	return usage, &version
}

// processStart approximates when this hook process began. Package
// initialization runs before main, so it is within milliseconds of exec —
// precise enough to bound work against a deadline the agent measures from the
// moment it spawned us.
var processStart = time.Now()

// sessionEndCondenseDeadline returns the wall-clock instant by which the eager
// condense must be done, for agents that run session-end inside their own
// shutdown under a hard cap (see agent.SessionEndBudgeter). The zero time means
// no deadline.
func sessionEndCondenseDeadline(ag agent.Agent) time.Time {
	budgeter, ok := agent.AsSessionEndBudgeter(ag)
	if !ok {
		return time.Time{}
	}
	budget := budgeter.SessionEndBudget()
	if budget <= 0 {
		return time.Time{}
	}
	return processStart.Add(budget)
}

// defaultTurnEndHookTimeout is the turn-end hook timeout assumed for agents
// that do not declare agent.TurnEndHookTimeouter, or declare a non-positive
// one. Cursor documents only a "platform default", OpenCode applies none (its
// plugin blocks on the hook), and external agents expose none, so it borrows
// the limit Codex and Copilot CLI enforce (their defaultHookTimeoutSec and
// hostDefaultHookTimeoutSec).
const defaultTurnEndHookTimeout = 30 * time.Second

// turnEndFinalizeDeadline returns when turn-end checkpoint finalization must
// stop waiting on the network so the hook finishes inside its host's timeout,
// measured from process start like the host's own clock.
func turnEndFinalizeDeadline(agentType types.AgentType) time.Time {
	hookTimeout := defaultTurnEndHookTimeout
	if ag, err := agent.GetByAgentType(agentType); err == nil {
		if timeouter, ok := agent.AsTurnEndHookTimeouter(ag); ok {
			if declared := timeouter.TurnEndHookTimeout(); declared > 0 {
				hookTimeout = declared
			}
		}
	}
	return processStart.Add(agent.TurnEndBudgetWithin(hookTimeout))
}

// endSessionNow runs the canonical "this session is over" sequence: it marks the
// session ended (firing the SessionStop transition → PhaseEnded + EndedAt) and
// eagerly condenses its pending work so PostCommit need not. This prevents
// zombie ENDED sessions from accumulating and causing O(N) overhead on every
// future commit (GitHub issue #591). It is shared by the SessionStop hook
// (handleLifecycleSessionEnd) and the exited-session sweep
// (finalizeExitedSessions), so the two stay in lockstep.
//
// The condense is fail-open. Doctor retries no-files ENDED sessions; an error
// marking the session ended is returned so callers can react, and skips the
// condense since the state may be inconsistent. event may be nil when no hook
// event drives the end (the sweep), which skips event-metadata persistence.
// guard is forwarded to markSessionEnded (see there); when it skips the end,
// the condense is skipped too and ended is false.
//
// condenseDeadline, when non-zero, bounds only the condense — never the
// mark-ended write, so the cheap step that un-sticks the session from `entire
// status` is never the one given up on. The bound is best-effort: it cancels git
// subprocesses and any context-aware step, but condensation does not poll ctx
// between stages, so it curtails rather than guarantees. Its purpose is to stop
// short of a host that kills the hook's whole process tree (Codex) rather than
// to make condensation interruptible.
//
// Leaving mark-ended unbounded is not the same as guaranteeing it. It runs under
// MutateSessionState, whose flock acquire blocks (WithSessionLockWait is opt-in,
// and only TurnStart opts in), so a concurrent turn-end condense holding the
// same per-session lock can push it past the host's cap and get the whole tree
// killed. The exited-owner sweep is the backstop for that: the session is
// reclaimed on the next `entire status` / `entire doctor`.
//
// Condensation reserves its checkpoint ID in session state before the durable
// write. If the process dies after the checkpoint lands but before the remaining
// bookkeeping is saved, a retry writes the same ID instead of creating a second
// checkpoint. Doctor also reconciles the pre-reservation state left by older
// versions when it can prove the stored session range and transcript match.
func endSessionNow(ctx context.Context, event *agent.Event, sessionID string, guard func(*strategy.SessionState) bool, condenseDeadline time.Time, when endedAtPolicy) (ended bool, err error) {
	ended, err = markSessionEnded(ctx, event, sessionID, guard, when)
	if err != nil || !ended {
		return ended, err
	}
	condenseEndedSession(ctx, sessionID, condenseDeadline)
	return true, nil
}

func condenseEndedSession(ctx context.Context, sessionID string, condenseDeadline time.Time) {
	logCtx := logging.WithComponent(ctx, "lifecycle")
	if !condenseDeadline.IsZero() {
		if remaining := time.Until(condenseDeadline); remaining <= 0 {
			logging.Info(logCtx, "skipping eager condense: session-end budget already spent",
				slog.String("session_id", sessionID))
			return
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, condenseDeadline)
		defer cancel()
	}
	if condErr := GetStrategy(ctx).CondenseAndMarkFullyCondensed(ctx, sessionID); condErr != nil {
		logging.Warn(logCtx, "eager condense on session end failed",
			slog.String("session_id", sessionID),
			slog.String("error", condErr.Error()))
	}
}

// handleLifecycleSubagentStart handles subagent start: it captures pre-task
// state, or records a deferred launch marker (Event.DeferredCompletion), or
// registers a Codex child — exactly one of the three, depending on the event.
func handleLifecycleSubagentStart(ctx context.Context, ag agent.Agent, event *agent.Event) error {
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())
	logging.Info(logCtx, "subagent started",
		slog.String("event", event.Type.String()),
		slog.String("session_id", event.SessionID),
		slog.String("tool_use_id", event.ToolUseID),
		slog.String("transcript", event.SessionRef),
	)

	if ag.Type() == agent.AgentTypeCodex {
		if event.SubagentID == "" || event.TurnID == "" || event.ToolUseID == "" {
			return errors.New("invalid codex subagent start: agent, turn, and tool IDs are required")
		}
		// The ledger is authoritative. Persist it before the generic capture,
		// whose worktree read is intentionally best effort for Codex children.
		if err := GetStrategy(ctx).EnsureSessionExists(ctx, event.SessionID, ag.Type()); err != nil {
			return fmt.Errorf("ensure codex subagent session: %w", err)
		}
		if err := strategy.MutateSessionState(ctx, event.SessionID, func(state *strategy.SessionState) error {
			state.RegisterSubagent(event.SubagentID, event.TurnID)
			state.EnsureTaskRecord(session.TaskRecord{
				ToolUseID: event.ToolUseID, AgentID: event.SubagentID, StartedAt: time.Now(),
				SubagentType: event.SubagentType, TaskDescription: event.TaskDescription,
			})
			return nil
		}); err != nil {
			return fmt.Errorf("register codex subagent: %w", err)
		}
		if err := CapturePreTaskState(ctx, event.SessionID, event.ToolUseID); err != nil {
			logging.Warn(logCtx, "best-effort codex pre-task capture failed", slog.String("error", err.Error()))
		}
		return nil
	}

	if event.DeferredCompletion {
		return recordDeferredTaskLaunch(logCtx, event)
	}

	// Capture pre-task state
	if err := CapturePreTaskState(ctx, event.SessionID, event.ToolUseID); err != nil {
		return fmt.Errorf("failed to capture pre-task state: %w", err)
	}

	return nil
}

// declaredSubagentTranscript returns the agent-declared subagent transcript path
// when it names a file that exists, else "".
//
// A declared-but-missing path warns rather than falling through silently: it means
// the agent's contract and its behaviour disagree.
func declaredSubagentTranscript(ctx context.Context, event *agent.Event) string {
	declared := strings.TrimSpace(event.SubagentTranscriptPath)
	if declared == "" {
		return ""
	}
	if !fileExists(declared) {
		logging.Warn(ctx, "agent declared a subagent transcript that does not exist",
			slog.String("path", declared),
			slog.String("agent_id", event.SubagentID))
		return ""
	}
	return declared
}

// handleLifecycleSubagentEnd handles subagent completion. It dispatches on
// event.Final — never on any payload sentinel — to tell a real completion
// signal (SubagentStop) from the launch-time PostToolUse (post-task) stub:
//
//   - event.Final == true (SubagentStop): the authoritative final capture.
//     See handleSubagentStopFinal.
//   - event.Final == false, background launch (reported by the agent via
//     event.SubagentLaunch, else run_in_background in ToolInput): post-task
//     fires seconds after launch, before any real work
//     happens. Records an in-flight marker and defers the real capture to
//     SubagentStop instead of completing the record from the stub.
//   - event.Final == false, foreground: post-task fires at true completion, so
//     the record is completed immediately via completeSubagentTaskRecord.
//     ensureSessionState creates a missing parent session state for this path (the Final path deliberately never
//     resurrects state — see handleSubagentStopFinal's zombie guard).
func handleLifecycleSubagentEnd(ctx context.Context, ag agent.Agent, event *agent.Event) error {
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())
	if event.SubagentType == "" && event.TaskDescription == "" {
		// Extract subagent type and description from tool input
		event.SubagentType, event.TaskDescription = ParseSubagentTypeAndDescription(event.ToolInput)
	}
	if ag.Type() == agent.AgentTypeCodex && event.ProvisionalSubagentStop {
		if event.SubagentID == "" || event.TurnID == "" {
			return errors.New("invalid codex provisional subagent stop: agent and turn IDs are required")
		}
		if err := GetStrategy(ctx).EnsureSessionExists(ctx, event.SessionID, ag.Type()); err != nil {
			return fmt.Errorf("ensure codex subagent session: %w", err)
		}
		// Codex's stop hook is deliberately not completion: its rollout can
		// still be changing. Record only the observation for later transcript
		// reconciliation; do not capture the parent worktree or mark a task done.
		err := strategy.MutateSessionState(logCtx, event.SessionID, func(state *strategy.SessionState) error {
			if state.Phase == session.PhaseEnded || state.EndedAt != nil {
				return strategy.ErrMutationSkip
			}
			state.RecordSubagentStop(event.SubagentID, event.TurnID)
			state.UpdateSubagentTranscriptPaths(event.SubagentID, event.SubagentTranscriptPath, "")
			return nil
		})
		if errors.Is(err, strategy.ErrStateNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("record codex provisional subagent stop: %w", err)
		}
		return nil
	}

	if event.Final {
		return handleSubagentStopFinal(logCtx, ag, event)
	}

	if isBackgroundLaunch(logCtx, event) {
		return recordInFlightTaskLaunch(logCtx, event)
	}

	return completeSubagentTaskRecord(logCtx, ag, event, subagentCaptureOptions{
		ensureSessionState: true,
		analyzerFilesOnly:  event.SubagentFilesFromTranscript,
	})
}

// recordInFlightTaskLaunch handles a background Task launch (Claude Code's
// run_in_background post-task stub). The real capture happens at
// SubagentStop (handleSubagentStopFinal), which is the first point that sees
// the subagent's actual work.
//
// A launch replaces an existing record for its ToolUseID unless the event is
// SubagentLaunchIdempotent: a launch keyed by the subagent itself (Claude
// Code's SubagentStart for Workflow agents) can repeat, and must not reset a
// record its SubagentStop already completed while that record is still in
// session state.
func recordInFlightTaskLaunch(logCtx context.Context, event *agent.Event) error {
	logging.Debug(logCtx, "background subagent launch detected; deferring capture to subagent-stop",
		slog.String("session_id", event.SessionID),
		slog.String("tool_use_id", event.ToolUseID),
		slog.String("agent_id", event.SubagentID),
	)
	return recordTaskLaunchMarker(logCtx, event, func(state *strategy.SessionState, rec session.TaskRecord) {
		if event.SubagentLaunchIdempotent {
			state.EnsureTaskRecord(rec)
			return
		}
		state.AddTaskRecord(rec)
	})
}

// recordDeferredTaskLaunch handles a start hook that already carries full
// identity and whose completion is a later Final event
// (Event.DeferredCompletion). EnsureTaskRecord rather than AddTaskRecord: a
// start replayed after the Final completed the record must enrich, never
// overwrite, so a completed record is never reopened. A start reaching an
// ended session records nothing: its stop is dropped for the ended parent
// (handleSubagentStopFinal) and the SessionEnd sweep has run, so the record
// would stay live forever.
func recordDeferredTaskLaunch(logCtx context.Context, event *agent.Event) error {
	logging.Debug(logCtx, "deferred-completion subagent start detected; deferring capture to subagent-stop",
		slog.String("session_id", event.SessionID),
		slog.String("tool_use_id", event.ToolUseID),
		slog.String("agent_id", event.SubagentID),
	)
	return recordTaskLaunchMarker(logCtx, event, func(state *strategy.SessionState, rec session.TaskRecord) {
		if state.IsEnded() {
			logging.Info(logCtx, "skipping subagent start: parent session already ended",
				slog.String("session_id", event.SessionID),
				slog.String("tool_use_id", event.ToolUseID))
			return
		}
		_ = state.EnsureTaskRecord(rec)
	})
}

// taskStartedAt is the task record's StartedAt: the agent's own call start when
// it reports one, else now.
func taskStartedAt(event *agent.Event) time.Time {
	if !event.SubagentStartedAt.IsZero() {
		return event.SubagentStartedAt
	}
	return time.Now()
}

// recordTaskLaunchMarker writes the launch-time task record through mutate.
// Both callers' records run until a later Final stop, so they are Background
// (session.TaskRecord.Background) and overlapping tasks see them in flight.
// Tolerates strategy.ErrStateNotFound the way the completion producers do: a
// launch can arrive before session state exists, and the Final capture
// creates the record itself in that case.
func recordTaskLaunchMarker(logCtx context.Context, event *agent.Event, mutate func(*strategy.SessionState, session.TaskRecord)) error {
	rec := session.TaskRecord{
		ToolUseID:       event.ToolUseID,
		AgentID:         event.SubagentID,
		StartedAt:       taskStartedAt(event),
		Background:      true,
		SubagentType:    event.SubagentType,
		TaskDescription: event.TaskDescription,
	}
	mutErr := strategy.MutateSessionState(logCtx, event.SessionID, func(state *strategy.SessionState) error {
		mutate(state, rec)
		return nil
	})
	switch {
	case errors.Is(mutErr, strategy.ErrStateNotFound):
		logging.Info(logCtx, "no session state to record task launch marker on",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID))
	case mutErr != nil:
		logging.Warn(logCtx, "failed to record task launch marker",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID),
			slog.String("error", mutErr.Error()))
	}
	return nil
}

// handleSubagentStopFinal is the authoritative final capture, run for
// SubagentStop (event.Final == true) and, via captureInFlightTaskFinal, for
// SessionEnd's sweep of any task still in flight when the session closes. It
// guards against a late SubagentStop resurrecting an ended/swept session —
// creating parent state here would mint a zombie session, the exact class the
// session sweep exists to prevent — then completes the record (bypassing the
// no-changes skip gate: a read-only subagent still produced a transcript worth
// materializing). Completion happens LAST, inside completeSubagentTaskRecord's
// exactly-once mutation (strategy.CompleteTaskRecord), so a failed capture —
// analyzer error, worktree error — leaves an existing record live for the
// SessionEnd sweep to retry, and two Final events racing for the same ToolUseID
// complete it exactly once (the loser's extraction is discarded; nothing was
// written). CompletionWithoutLaunch events may create the record here, but
// only while their parent session exists and is active.
//
// The state loaded at the top of the function is only good for the zombie
// guard above (state missing entirely), the live-record skip check, and
// logging: it predates the capture that follows, and a racing SessionEnd can
// land during that window (both serialize on the per-session gate, so the
// interleaving reduces to ordering). The eager-condense decision near the end
// of the function therefore reloads session state and decides on that fresh
// phase, never on this initial snapshot.
func handleSubagentStopFinal(logCtx context.Context, ag agent.Agent, event *agent.Event) error {
	state, err := strategy.LoadSessionState(logCtx, event.SessionID)
	if err != nil {
		// A real load failure (corrupt/unreadable state file) — distinct from
		// the state simply not existing, for which LoadSessionState returns
		// (nil, nil) and the branch below logs truthfully.
		logging.Warn(logCtx, "skipping subagent-stop capture: failed to load session state",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID),
			slog.String("error", err.Error()))
		return nil
	}
	if state == nil {
		// Session state missing entirely (ended and swept, or never existed).
		// The subagent transcript remains on disk in the agent's own directory;
		// there is nothing here to attach it to, and re-creating session state
		// for a late event would resurrect a zombie session. Nothing to
		// complete either: the record lived on that same missing state.
		logging.Info(logCtx, "skipping subagent-stop capture: session state not found",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID))
		return nil
	}

	// Claude Code's SubagentStop names the subagent but not the tool_use_id
	// that launched it. Find the launch record by agent ID and adopt its
	// ToolUseID, which keys the exactly-once completion and the checkpoint's
	// tasks/<tool_use_id>/ tree.
	newExecution := false
	keyedByAgentID := event.ToolUseID == "" && !event.CompletionWithoutLaunch
	if keyedByAgentID {
		event.ToolUseID, newExecution = taskRecordKeyForStop(state, event)
	}
	if event.CompletionWithoutLaunch {
		key := completionRecordKey(state, event)
		if key != event.ToolUseID && state.FindTaskRecord(key) == nil {
			logging.Info(logCtx, "subagent-stop reuses another call's tool_use_id; recording it under its own key",
				slog.String("session_id", event.SessionID),
				slog.String("tool_use_id", event.ToolUseID),
				slog.String("task_key", key),
				slog.String("agent_id", event.SubagentID))
		}
		event.ToolUseID = key
	}

	marker := state.FindTaskRecord(event.ToolUseID)
	if event.CompletionWithoutLaunch && state.IsEnded() {
		logging.Info(logCtx, "skipping completion-only subagent capture: parent session already ended",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID))
		return nil
	}
	if (marker == nil && !event.CompletionWithoutLaunch && !newExecution) || (marker != nil && !marker.CompletedAt.IsZero()) {
		// No live marker: this ToolUseID was already completed at launch-time
		// post-task (foreground task), or another Final event for the same
		// ToolUseID (a duplicate SubagentStop, or a race against the
		// SessionEnd final capture) already completed it. Skip.
		// An event carrying a SubagentID or a subagent transcript path is the
		// louder variant: those fields mean a real subagent completed, so an
		// unclaimed skip is either the expected foreground dedup, a duplicate
		// event, or a misintegrated agent that sets Final without ever
		// emitting the launch-time marker — worth surfacing over Debug. A
		// CompletionWithoutLaunch event is an explicit exception: it requires
		// no launch marker, and duplicate completions are expected.
		// An event with no ToolUseID that matched no record is expected: a
		// Claude Code foreground subagent's SubagentStop arrives before the
		// PostToolUse that captures it, so there is nothing to complete yet.
		// So is a stop found only by agent ID whose record is complete: a
		// background agent stops again each time a child it launched wakes it.
		if !event.CompletionWithoutLaunch && !keyedByAgentID && event.ToolUseID != "" && (event.SubagentID != "" || event.SubagentTranscriptPath != "") {
			logging.Warn(logCtx, "no in-flight marker for completed subagent — foreground dedup, a duplicate event, or a misintegrated agent setting Final without launch markers",
				slog.String("session_id", event.SessionID),
				slog.String("tool_use_id", event.ToolUseID),
				slog.String("agent_id", event.SubagentID))
			return nil
		}
		logging.Debug(logCtx, "no live in-flight marker for subagent-stop; skipping duplicate/foreground/racing capture",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID),
			slog.String("agent_id", event.SubagentID),
			slog.String("agent_type", event.SubagentType))
		return nil
	}

	// SubagentStop payloads carry no tool_input, so event.SubagentType/
	// TaskDescription/SubagentID are typically empty at this point; the marker
	// recorded all three at launch time. Each field falls back independently —
	// not as an all-or-nothing pair — so a marker that only captured one of
	// them (e.g. a legacy marker written before a field existed) still
	// contributes what it has instead of being discarded wholesale.
	if marker != nil && marker.SubagentType != "" {
		event.SubagentType = marker.SubagentType
	}
	if marker != nil && marker.TaskDescription != "" {
		event.TaskDescription = marker.TaskDescription
	}
	if marker != nil && event.SubagentID == "" && marker.AgentID != "" {
		event.SubagentID = marker.AgentID
	}

	// analyzerFilesOnly: every capture reaching here is Final (marker or CompletionWithoutLaunch); see subagentCaptureOptions.analyzerFilesOnly.
	captureErr := completeSubagentTaskRecord(logCtx, ag, event, subagentCaptureOptions{
		bypassNoChangesSkip:     true,
		analyzerFilesOnly:       true,
		background:              true,
		claimUnrecordedNewFiles: !event.CompletionWithoutLaunch,
		eventFilesOnly:          event.SubagentTranscriptUnavailable,
	})
	if captureErr != nil {
		return captureErr
	}

	// The eager-condense decision below must use the FRESH phase, not the
	// snapshot loaded at the top of this function. That snapshot is only
	// valid for the zombie guard (missing state), the live-record check, and
	// logging above — the capture we just did is exactly the window where a
	// racing SessionEnd can flip the session to PhaseEnded (both serialize on
	// the per-session gate, so this reduces to ordering). Deciding on the
	// stale pre-capture phase would miss that transition and skip the eager
	// condense, leaving the record we just completed unmaterialized until some
	// later condensation that may never come.
	freshPhase := state.Phase
	if freshState, reloadErr := strategy.LoadSessionState(logCtx, event.SessionID); reloadErr != nil {
		// A read hiccup here must not silently skip the condense decision: if
		// the stale snapshot already said ended, fall back to it rather than
		// treating the reload failure as "not ended".
		logging.Warn(logCtx, "failed to reload session state after subagent-stop capture; falling back to pre-capture phase for condense decision",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID),
			slog.String("error", reloadErr.Error()))
	} else if freshState != nil {
		freshPhase = freshState.Phase
	} else {
		// Swept between capture and reload. The sweeper (finalizeExitedSessions
		// or endSessionNow) condenses as part of ending the session, so the
		// record we just completed is materialized by whoever removed the
		// state — there is nothing left here to condense from. Logged so this
		// is distinguishable from the read-error fallback above.
		logging.Debug(logCtx, "session state swept during subagent-stop capture; leaving the condense to the sweeper",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID))
	}

	if freshPhase == session.PhaseEnded {
		// The session ended before or during this SubagentStop's capture.
		// Trigger the same eager condense SessionEnd uses so the
		// newly-completed record is materialized into a permanent checkpoint
		// now rather than lingering on ended session state.
		if condErr := GetStrategy(logCtx).CondenseAndMarkFullyCondensed(logCtx, event.SessionID); condErr != nil {
			logging.Warn(logCtx, "eager condense after late subagent-stop capture failed",
				slog.String("session_id", event.SessionID),
				slog.String("error", condErr.Error()))
		}
	}

	return nil
}

// taskRecordKeyForStop picks the task record a stop that names its subagent
// but not its tool call completes, by agent ID; a live record wins.
//
// When the adapter named the stop's run (SubagentRunID), an agent ID alone
// does not identify the execution: Claude Code resumes a Workflow run with its
// agents' IDs, so a completed record for the ID may hold an earlier run that
// condensation has not removed yet, and a launch for the later run found that
// record and added none. Such a stop completes the record already holding its
// run's transcript (a repeated stop), else a new record: keyed by the agent ID
// when that key is free, otherwise by agent and run. newExecution reports the
// new record, which CompleteTaskRecord creates.
func taskRecordKeyForStop(state *strategy.SessionState, event *agent.Event) (key string, newExecution bool) {
	rec := state.FindTaskRecordByAgentID(event.SubagentID)
	if rec != nil && rec.CompletedAt.IsZero() {
		return rec.ToolUseID, false
	}
	if event.SubagentRunID == "" || event.SubagentTranscriptPath == "" || event.SubagentID == "" {
		if rec == nil {
			return "", false
		}
		return rec.ToolUseID, false
	}
	transcript := filepath.Clean(event.SubagentTranscriptPath)
	for _, existing := range state.TaskRecords {
		if existing.AgentID == event.SubagentID && existing.DeclaredTranscriptPath != "" &&
			filepath.Clean(existing.DeclaredTranscriptPath) == transcript {
			return existing.ToolUseID, false
		}
	}
	if state.FindTaskRecord(event.SubagentID) == nil {
		return event.SubagentID, true
	}
	return event.SubagentID + "-" + event.SubagentRunID, true
}

// subagentCaptureOptions controls completeSubagentTaskRecord's behavior across
// its two callers (launch-time foreground capture vs. SubagentStop final
// capture).
type subagentCaptureOptions struct {
	// bypassNoChangesSkip, when true, completes the record even when no file
	// changes were detected. Only set for Final (SubagentStop) captures: a
	// read-only background subagent (e.g. a reviewer) still produced a
	// transcript worth materializing, and this is the only chance to record it.
	bypassNoChangesSkip bool

	// analyzerFilesOnly, when true, skips the whole-worktree
	// LoadPreTaskState/DetectFileChanges merge in completeSubagentTaskRecord and
	// captures only event.ModifiedFiles plus the transcript-analyzer-extracted
	// files. Set ONLY for any Final capture whose launch was recorded in flight
	// or learned at stop time (SubagentStop) — see the comment on that skip in
	// completeSubagentTaskRecord for the attribution rationale. Never set for
	// the foreground launch-time path, which keeps its original (correct,
	// worktree-scan-based) behavior unchanged.
	analyzerFilesOnly bool

	// background marks the record as a background task's
	// (session.TaskRecord.Background), including one this capture creates
	// because no launch marker exists (a resumed run under a new key, or a
	// completion without a launch), so overlapping tasks still see it.
	background bool

	// claimUnrecordedNewFiles, with analyzerFilesOnly, also captures untracked
	// files created since the task launched that no session in the worktree
	// has recorded. See unrecordedNewFilesSinceLaunch.
	claimUnrecordedNewFiles bool

	// eventFilesOnly means the agent has no standalone child transcript at all
	// (Event.SubagentTranscriptUnavailable) — its child activity lives only in
	// a shared parent transcript. Do not resolve or scan a child transcript;
	// rely solely on event.ModifiedFiles. Keyed on transcript unavailability,
	// not on CompletionWithoutLaunch: a completion whose identity was learned
	// at stop time can still declare a real child transcript worth scanning.
	eventFilesOnly bool

	// ensureSessionState, when true, creates missing session state before
	// completing the record.
	// Set only for the foreground path; the Final path must never resurrect a
	// swept session (handleSubagentStopFinal's zombie guard).
	ensureSessionState bool
}

// fetchSubagentTranscriptForCapture asks an agent whose subagents are
// re-exportable sessions (SubagentTranscriptFetcher) for the child transcript
// when nothing declared or resolved one: OpenCode's subagent-stop, which
// declares no path, or a record still in flight when SessionEnd completes it. Without it the
// record completes with no files, and condensation's later fetch restores the
// transcript but not the attribution. On success the event is updated to
// match — transcript declared, available, and token usage filled when the hook
// had none. Returns "" when the agent cannot fetch or the fetch fails.
func fetchSubagentTranscriptForCapture(logCtx context.Context, ag agent.Agent, event *agent.Event) string {
	fetcher, ok := agent.AsSubagentTranscriptFetcher(ag)
	if !ok || event.SubagentID == "" {
		return ""
	}
	path, err := agent.FetchSubagentTranscript(logCtx, fetcher, event.SubagentID, event.ToolUseID, event.SubagentStartedAt, time.Time{})
	if err != nil {
		logging.Warn(logCtx, "could not fetch subagent transcript for capture; completing the task without it",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID),
			slog.String("error", err.Error()))
		// The child's transcript lives only in the agent's store, so no
		// generic layout path can stand in for it; condensation fetches again.
		event.SubagentTranscriptUnavailable = true
		return ""
	}
	event.SubagentTranscriptPath = path
	event.SubagentTranscriptUnavailable = false
	if event.TokenUsage == nil {
		if calc, ok := agent.AsTokenCalculator(ag); ok {
			if data, rerr := ag.ReadTranscript(path); rerr == nil {
				if usage, cerr := calc.CalculateTokenUsage(data, 0); cerr == nil {
					event.TokenUsage = usage
				}
			}
		}
	}
	return path
}

// subagentTranscriptAndFiles selects the capture's trusted file source. Some
// adapters provide exact child-scoped files because the child has no standalone
// transcript; other agents retain the established transcript-analyzer path.
func subagentTranscriptAndFiles(
	logCtx context.Context,
	ag agent.Agent,
	event *agent.Event,
	opts subagentCaptureOptions,
) (string, []string, error) {
	var transcriptPath string
	if !opts.eventFilesOnly {
		transcriptPath = declaredSubagentTranscript(logCtx, event)
		if transcriptPath == "" {
			transcriptPath = ResolveAgentTranscriptPath(filepath.Dir(event.SessionRef), event.SessionID, event.SubagentID)
		}
	}
	if transcriptPath == "" {
		if fetched := fetchSubagentTranscriptForCapture(logCtx, ag, event); fetched != "" {
			transcriptPath = fetched
			opts.eventFilesOnly = false
		}
	}

	modifiedFiles := append([]string(nil), event.ModifiedFiles...)
	analyzer, ok := agent.AsTranscriptAnalyzer(ag)
	switch {
	case opts.eventFilesOnly, !ok:
		return transcriptPath, modifiedFiles, nil
	case opts.analyzerFilesOnly && transcriptPath == "":
		// Scanning event.SessionRef here would attribute the parent transcript's
		// entire file activity to one background task.
		logging.Warn(logCtx, "subagent transcript unresolvable; final capture proceeding without file attribution",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID),
			slog.String("agent_id", event.SubagentID))
		return transcriptPath, modifiedFiles, nil
	}

	transcriptToScan := event.SessionRef
	if transcriptPath != "" {
		transcriptToScan = transcriptPath
	}
	files, _, err := analyzer.ExtractModifiedFilesFromOffset(logCtx, transcriptToScan, 0)
	if err != nil && opts.analyzerFilesOnly {
		// With no worktree-diff backup, leave the live record for SessionEnd to
		// retry rather than permanently completing it as read-only.
		logging.Warn(logCtx, "failed to extract modified files from subagent; aborting final capture",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID),
			slog.String("error", err.Error()))
		return "", nil, fmt.Errorf("extract modified files from subagent transcript: %w", err)
	}
	if err != nil {
		logging.Warn(logCtx, "failed to extract modified files from subagent", slog.String("error", err.Error()))
		return transcriptPath, modifiedFiles, nil
	}
	return transcriptPath, mergeUnique(modifiedFiles, files), nil
}

// taskUsageRecountable reports whether a completed task's usage was computed
// from its transcript in a way condensation can repeat on the transcript it
// stores (session.TaskRecord.TokenUsageFromTranscript). Not for usage the event
// reported, nor for Codex: a Codex child's usage comes from its rollout
// inventory, which leaves it nil on purpose for a forked child whose rollout
// carries the parent's history, and recounting that rollout from its start
// would add the parent's tokens. Nor for a child session
// (agent.ChildSessionSubagents): its usage is credited to the parent's total at
// completion, and the task entry must show the same figure. A child that stops
// only at true completion has its full usage by then; one whose export failed
// keeps no usage in either place.
func taskUsageRecountable(ag agent.Agent, event *agent.Event) bool {
	if _, childSession := agent.AsChildSessionSubagents(ag); childSession {
		return false
	}
	return event.TokenUsage == nil && ag.Type() != agent.AgentTypeCodex
}

// subagentTokenUsage computes a subagent's own token usage from its
// transcript, for agents whose stop payload carries none (Claude Code). nil
// when there is no transcript or the agent cannot compute usage from one.
func subagentTokenUsage(ctx context.Context, ag agent.Agent, event *agent.Event, transcriptPath string) *agent.TokenUsage {
	if transcriptPath == "" {
		return nil
	}
	data, err := ag.ReadTranscript(transcriptPath)
	if err != nil {
		logging.Warn(ctx, "failed to read subagent transcript for token usage",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID),
			slog.String("error", err.Error()))
		return nil
	}
	if len(data) == 0 {
		// An empty transcript records no usage; exact zero would claim it.
		return nil
	}
	return agent.CalculateTokenUsage(ctx, ag, data, 0, "")
}

// completeSubagentTaskRecord detects a completed subagent invocation's changes
// and completes its durable task record (#2058): files, labels, tokens, and the
// declared transcript path land on the record; condensation later materializes
// the transcript into the checkpoint.
func completeSubagentTaskRecord(logCtx context.Context, ag agent.Agent, event *agent.Event, opts subagentCaptureOptions) error {
	subagentTranscriptPath, modifiedFiles, err := subagentTranscriptAndFiles(logCtx, ag, event, opts)
	if err != nil {
		return err
	}

	// Log context
	subagentEndAttrs := []any{
		slog.String("event", event.Type.String()),
		slog.String("session_id", event.SessionID),
		slog.String("tool_use_id", event.ToolUseID),
	}
	if event.SubagentID != "" {
		subagentEndAttrs = append(subagentEndAttrs, slog.String("agent_id", event.SubagentID))
	}
	if subagentTranscriptPath != "" {
		subagentEndAttrs = append(subagentEndAttrs, slog.String("subagent_transcript", subagentTranscriptPath))
	}
	logging.Info(logCtx, "subagent completed", subagentEndAttrs...)

	// Load pre-task state and detect file changes.
	// If no pre-task state exists (agent doesn't support pre-task hook), fall back
	// to the session's pre-prompt state. Without either, DetectFileChanges receives
	// nil and treats ALL untracked files as new — which would create spurious task
	// checkpoints for pre-existing untracked files (e.g., .github/hooks/entire.json).
	//
	// Skipped entirely when opts.analyzerFilesOnly is set. DetectFileChanges is a
	// git-status scan of the ENTIRE worktree against the launch-time pre-task
	// baseline. For a foreground capture that's correct: the parent is blocked on
	// the subagent, so the worktree delta since launch really is the subagent's.
	// For a background Final (SubagentStop/SessionEnd) capture, launch and
	// completion can be minutes to hours apart, so the same scan sweeps in
	// whatever the parent — or any other concurrent agent — changed in the
	// meantime, misattributing it to this task's checkpoint. Falling back to only
	// event.ModifiedFiles plus the analyzer-extracted files can under-capture a
	// subagent's shell side-effect files that its transcript never names, and
	// deletions by the subagent are also uncapturable in analyzer-only mode
	// (only the worktree scan detects them), but those are the lesser
	// failures: over-capture steals attribution from someone else's work,
	// which is worse and harder to notice. claimUnrecordedNewFiles narrows the
	// shell side-effect gap for new files; see unrecordedNewFilesSinceLaunch.
	preState, preErr := LoadPreTaskState(logCtx, event.ToolUseID)
	if preErr != nil {
		logging.Warn(logCtx, "failed to load pre-task state",
			slog.String("error", preErr.Error()))
	}
	var changes *FileChanges
	if !opts.analyzerFilesOnly {
		var preUntrackedFiles []string
		if preState != nil {
			preUntrackedFiles = preState.PreUntrackedFiles()
		}
		var changesErr error
		changes, changesErr = DetectFileChanges(logCtx, preUntrackedFiles)
		if changesErr != nil {
			logStatusDegrade(logCtx, "failed to compute file changes", changesErr)
		}
		if changes != nil && preState != nil && preState.UntrackedScanSkipped {
			// Same degradation as turn-end: without a pre-task baseline, every
			// untracked file would be misreported as created by this task.
			logging.Warn(logCtx, "skipping new-file detection: pre-task untracked scan was skipped")
			changes.New = nil
		}
	}

	// Get worktree root and normalize paths
	repoRoot, err := paths.WorktreeRoot(logCtx)
	if err != nil {
		return fmt.Errorf("failed to get worktree root: %w", err)
	}

	// The transcript records what the subagent wrote at some point in its run, not
	// what is still uncommitted. When the subagent committed its own work mid-turn
	// (the scenario TestSingleSessionSubagentCommitInTurn covers), that commit has
	// already condensed the session, so there is nothing left pending. Keeping
	// those paths defeats the "no changes, skip" gate below and leaves files
	// pending after condensation that no commit will ever claim.
	//
	// filterToUncommittedFiles is the same guard the turn-end path already applies
	// for this exact reason; it fails open, so a git error keeps the list as-is
	// rather than silently dropping a real checkpoint.
	subagentFiles := FilterAndNormalizePaths(modifiedFiles, repoRoot)
	uncommittedSubagentFiles := filterToUncommittedFiles(logCtx, subagentFiles, repoRoot)
	relModifiedFiles := uncommittedSubagentFiles
	var relNewFiles, relDeletedFiles []string
	if changes != nil {
		// changes come from git status, so they are uncommitted by construction.
		relNewFiles = FilterAndNormalizePaths(changes.New, repoRoot)
		relDeletedFiles = FilterAndNormalizePaths(changes.Deleted, repoRoot)
		relModifiedFiles = mergeUnique(relModifiedFiles, FilterAndNormalizePaths(changes.Modified, repoRoot))
	}
	if opts.analyzerFilesOnly && opts.claimUnrecordedNewFiles {
		relNewFiles = mergeUnique(relNewFiles, unrecordedNewFilesSinceLaunch(logCtx, event, repoRoot))
	}
	relModifiedFiles, relNewFiles, relDeletedFiles = strategy.FilterTrackableChanges(logCtx, repoRoot, relModifiedFiles, relNewFiles, relDeletedFiles)

	// A foreground subagent that committed some of its own work gets its record
	// in that commit's checkpoint (attachTaskToCommitCheckpoint). Whatever it
	// left uncommitted still completes a record below, for the commit that
	// later carries it.
	attachedToCommit := false
	if !opts.bypassNoChangesSkip {
		committedFiles := withoutFiles(subagentFiles, uncommittedSubagentFiles)
		attachedToCommit = attachTaskToCommitCheckpoint(logCtx, ag, event, opts, preState, subagentTranscriptPath, committedFiles)
	}

	// If no changes, skip — unless this is a Final (SubagentStop) capture: a
	// read-only background subagent (e.g. a reviewer) still produced a
	// transcript worth materializing, and SubagentStop is the only chance to
	// record it (bypassNoChangesSkip is never set for the foreground
	// launch-time path, which keeps its original skip-on-no-changes behavior).
	if len(relModifiedFiles) == 0 && len(relNewFiles) == 0 && len(relDeletedFiles) == 0 {
		if !opts.bypassNoChangesSkip {
			if !attachedToCommit {
				logging.Info(logCtx, "no file changes detected, skipping task record")
			}
			_ = CleanupPreTaskState(logCtx, event.ToolUseID) //nolint:errcheck // best-effort cleanup
			return nil
		}
		logging.Info(logCtx, "no file changes detected but completing record anyway (final subagent-stop capture)")
	}

	if opts.ensureSessionState {
		if err := GetStrategy(logCtx).EnsureSessionExists(logCtx, event.SessionID, ag.Type()); err != nil {
			return fmt.Errorf("failed to ensure session state: %w", err)
		}
	}

	files := mergeUnique(mergeUnique(relModifiedFiles, relNewFiles), relDeletedFiles)
	rec := subagentTaskRecord(logCtx, ag, event, opts.background, subagentTranscriptPath, files)
	// Exactly-once needs an identity to be "once" about. Copilot CLI's
	// SubagentEnd carries no correlation ID at all, so every one of its
	// subagents keys on "" — the claim would match the first one's completed
	// record and silently drop each later subagent's files. Merge instead, the
	// same shape multi-turn Droid Workers use.
	if event.ToolUseID == "" && event.SubagentID == "" {
		if err := strategy.UpsertCompletedTaskRecord(logCtx, event.SessionID, rec); err != nil {
			return fmt.Errorf("failed to record uncorrelated task: %w", err)
		}
		_ = CleanupPreTaskState(logCtx, event.ToolUseID) //nolint:errcheck // best-effort cleanup
		return nil
	}
	var completed bool
	if _, ok := agent.AsChildSessionSubagents(ag); ok {
		callStartedAt := event.SubagentStartedAt
		if event.SessionEndSweep {
			callStartedAt = time.Time{}
		}
		completed, err = strategy.CompleteChildSessionTaskRecord(logCtx, event.SessionID, rec, callStartedAt)
	} else {
		completed, err = strategy.CompleteTaskRecord(logCtx, event.SessionID, rec)
	}
	if err != nil {
		return fmt.Errorf("failed to complete task record: %w", err)
	}
	if !completed {
		// A racing Final event won the exactly-once completion, or the session
		// state is gone (ended and swept mid-capture) — nothing was written.
		logging.Debug(logCtx, "task record not completed by this capture (raced or state gone)",
			slog.String("session_id", event.SessionID),
			slog.String("tool_use_id", event.ToolUseID))
	}

	_ = CleanupPreTaskState(logCtx, event.ToolUseID) //nolint:errcheck // best-effort cleanup
	return nil
}

// subagentTaskRecord builds the task record a subagent capture completes.
func subagentTaskRecord(logCtx context.Context, ag agent.Agent, event *agent.Event, background bool, transcriptPath string, files []string) session.TaskRecord {
	tokenUsage := event.TokenUsage
	if tokenUsage == nil {
		tokenUsage = subagentTokenUsage(logCtx, ag, event, transcriptPath)
	}
	return session.TaskRecord{
		ToolUseID:                event.ToolUseID,
		AgentID:                  event.SubagentID,
		StartedAt:                taskStartedAt(event),
		Background:               background,
		SubagentType:             event.SubagentType,
		TaskDescription:          event.TaskDescription,
		DeclaredTranscriptPath:   transcriptPath,
		TranscriptUnavailable:    event.SubagentTranscriptUnavailable,
		Files:                    files,
		TokenUsage:               tokenUsage,
		TokenUsageFromTranscript: taskUsageRecountable(ag, event),
	}
}

// attachTaskToCommitCheckpoint stores a foreground subagent's record in the
// checkpoint of its own commit made while it ran, and reports whether it took
// the record. That commit condensed the session before the record existed, so
// no later commit would carry the transcript for the files it holds.
//
// committedFiles are the files the subagent wrote that HEAD now has. A
// subagent with none, such as a read-only one running alongside the committer,
// is not attributed to any commit. Among the checkpoints condensed during the
// run, the record goes to the newest whose commit carries one of those files.
// When the write fails, the record waits in session state for turn end to
// retry it.
func attachTaskToCommitCheckpoint(
	logCtx context.Context,
	ag agent.Agent,
	event *agent.Event,
	opts subagentCaptureOptions,
	preState *PreTaskState,
	transcriptPath string,
	committedFiles []string,
) bool {
	if len(committedFiles) == 0 || preState == nil || preState.TurnCheckpointIDs == nil {
		return false
	}
	state, err := strategy.LoadSessionState(logCtx, event.SessionID)
	if err != nil || state == nil {
		return false
	}
	candidates := checkpointsCondensedSince(preState.TurnCheckpointIDs, state.TurnCheckpointIDs)
	strat := GetStrategy(logCtx)
	checkpointID := strat.TaskCheckpointForFiles(logCtx, candidates, committedFiles)
	if checkpointID.IsEmpty() {
		return false
	}
	rec := subagentTaskRecord(logCtx, ag, event, opts.background, transcriptPath, committedFiles)
	rec.CompletedAt = time.Now()
	attrs := []any{
		slog.String("session_id", event.SessionID),
		slog.String("tool_use_id", event.ToolUseID),
		slog.String("checkpoint_id", checkpointID.String()),
	}
	err = strat.AttachTaskToCheckpoint(logCtx, ag, state, rec, checkpointID)
	if err == nil {
		logging.Info(logCtx, "subagent committed its own work; added task record to that commit's checkpoint", attrs...)
		return true
	}
	if errors.Is(err, strategy.ErrTaskNotStorable) {
		return false
	}
	logging.Warn(logCtx, "failed to add task record to the checkpoint of the subagent's commit; will retry at turn end",
		append(attrs, slog.String("error", err.Error()))...)
	if mutErr := strategy.MutateSessionState(logCtx, event.SessionID, func(st *strategy.SessionState) error {
		st.PendingTaskAttachments = append(st.PendingTaskAttachments, session.TaskAttachment{
			CheckpointID: checkpointID.String(),
			Record:       rec,
		})
		return nil
	}); mutErr != nil {
		logging.Warn(logCtx, "failed to keep task record for retry", append(attrs, slog.String("error", mutErr.Error()))...)
		return false
	}
	return true
}

// checkpointsCondensedSince returns the checkpoints condensed after atStart was
// captured, newest first. The turn's list only grows while a foreground task
// runs, so they are its entries past atStart. An amend condenses into its
// commit's existing checkpoint and appends that ID again, so a repeated ID
// counts. A list that no longer extends atStart was reset, and yields none.
func checkpointsCondensedSince(atStart, current []string) []id.CheckpointID {
	if len(current) <= len(atStart) || !slices.Equal(current[:len(atStart)], atStart) {
		return nil
	}
	var condensed []id.CheckpointID
	for i := len(current) - 1; i >= len(atStart); i-- {
		checkpointID, err := id.NewCheckpointID(current[i])
		if err != nil || slices.Contains(condensed, checkpointID) {
			continue
		}
		condensed = append(condensed, checkpointID)
	}
	return condensed
}

// withoutFiles returns the files in all that are not in remove.
func withoutFiles(all, remove []string) []string {
	var kept []string
	for _, f := range all {
		if !slices.Contains(remove, f) {
			kept = append(kept, f)
		}
	}
	return kept
}

// unrecordedNewFilesSinceLaunch returns the untracked files created since a
// background task launched that no session in the worktree has recorded. A
// subagent's shell command can create files its transcript never names, and
// once the parent's next prompt starts they sit in that prompt's untracked
// baseline, so no later turn end claims them either.
//
// Files the parent created during its own turns are excluded: its turn ends
// recorded them. So are files another session has recorded. What remains can
// still include a file the user created while the parent was idle, or one an
// agent mid-turn has not recorded yet; claiming those only adds a session link
// to the commit that carries them, the same as a turn end claiming a user's
// edit made during an active turn.
//
// Returns nil when there is no launch baseline, when the scan cannot tell
// which files other sessions own, or when another background task in the
// worktree ran during this one: a new file could then be either task's, and
// the first to stop would claim both.
func unrecordedNewFilesSinceLaunch(ctx context.Context, event *agent.Event, repoRoot string) []string {
	preState, err := LoadPreTaskState(ctx, event.ToolUseID)
	if err != nil {
		logging.Warn(ctx, "failed to load pre-task state", slog.String("error", err.Error()))
		return nil
	}
	if preState == nil || preState.UntrackedScanSkipped {
		return nil
	}
	changes, err := DetectFileChanges(ctx, preState.PreUntrackedFiles())
	if err != nil {
		logStatusDegrade(ctx, "failed to compute files created since task launch", err)
		return nil
	}
	created := FilterAndNormalizePaths(changes.New, repoRoot)
	if len(created) == 0 {
		return nil
	}
	claims, ok, err := strategy.LoadBackgroundClaimContext(ctx, event.SessionID, event.ToolUseID)
	if err != nil || !ok {
		if err != nil {
			logging.Warn(ctx, "failed to list files recorded by sessions", slog.String("error", err.Error()))
		}
		return nil
	}
	if claims.Overlapped {
		logging.Info(ctx, "not claiming new untracked files: another background task overlapped this one",
			slog.Int("candidates", len(created)))
		return nil
	}
	unrecorded := make([]string, 0, len(created))
	for _, file := range created {
		if _, seen := claims.Recorded[file]; !seen {
			unrecorded = append(unrecorded, file)
		}
	}
	return unrecorded
}

// loadLiveTaskRecords returns sessionID's still-in-flight task records, or nil
// when there is no state (or it cannot be read — logged, best-effort).
func loadLiveTaskRecords(logCtx context.Context, sessionID string) []session.TaskRecord {
	state, err := strategy.LoadSessionState(logCtx, sessionID)
	if err != nil {
		logging.Warn(logCtx, "failed to load session state for in-flight task capture",
			slog.String("session_id", sessionID),
			slog.String("error", err.Error()))
		return nil
	}
	if state == nil {
		return nil
	}
	return state.LiveTaskRecords()
}

// completeLiveTaskRecords is the SessionEnd sweep: the session is closing with
// these tasks still in flight, so each gets the same completion SubagentStop
// would have performed, via the same handleSubagentStopFinal machinery (see
// captureInFlightTaskFinal). SessionEnd is every record's last completion
// chance, so it processes every live marker, and MUST run before the caller
// marks the session ended and eagerly condenses (endSessionNow), so the
// condense materializes the just-completed records.
// Best-effort: one task's failure does not stop the others.
func completeLiveTaskRecords(ctx context.Context, ag agent.Agent, sessionID, sessionRef string) {
	// One fetch budget for the whole sweep: each live record may re-export its child.
	ctx = agent.WithSubagentFetchBudget(ctx, agent.SubagentFetchBudget)
	logCtx := logging.WithAgent(logging.WithComponent(ctx, "lifecycle"), ag.Name())
	for _, task := range loadLiveTaskRecords(logCtx, sessionID) {
		captureInFlightTaskFinal(logCtx, ag, sessionID, sessionRef, task)
	}
}

// captureInFlightTaskFinal runs the SessionEnd sweep's final capture for a
// single in-flight task by synthesizing the same Event shape a real
// SubagentStop would carry (SubagentStop payloads carry no tool_input either,
// which is why the marker itself is the source for SubagentType/
// TaskDescription/AgentID here) and delegating to handleSubagentStopFinal —
// the exact machinery a genuine late SubagentStop would run, including the
// exactly-once completion guard against a real SubagentStop for the same task
// arriving around the same time.
func captureInFlightTaskFinal(logCtx context.Context, ag agent.Agent, sessionID, sessionRef string, task session.TaskRecord) {
	event := &agent.Event{
		Type:            agent.SubagentEnd,
		SessionID:       sessionID,
		SessionRef:      sessionRef,
		ToolUseID:       task.ToolUseID,
		SubagentID:      task.AgentID,
		SubagentType:    task.SubagentType,
		TaskDescription: task.TaskDescription,
		// The record's start scopes a re-export to this call (OpenCode).
		SubagentStartedAt: task.StartedAt,
		Final:             true,
		SessionEndSweep:   true,
		Timestamp:         time.Now(),
	}
	if err := handleSubagentStopFinal(logCtx, ag, event); err != nil {
		logging.Warn(logCtx, "failed to finalize in-flight task at session end",
			slog.String("session_id", sessionID),
			slog.String("tool_use_id", task.ToolUseID),
			slog.String("error", err.Error()))
	}
}

// resolveSubagentSessionLink reports whether this turn belongs to a subagent
// session spawned by a parent task invocation. It fails closed: an agent that
// does not model detached subagent sessions, or a link that cannot be read,
// leaves the turn on the ordinary session-checkpoint path.
func resolveSubagentSessionLink(
	ctx context.Context,
	ag agent.Agent,
	transcriptRef string,
) (agent.SubagentSessionLink, bool) {
	resolver, ok := agent.AsSubagentSessionResolver(ag)
	if !ok {
		return agent.SubagentSessionLink{}, false
	}
	link, isSubagent := resolver.ResolveSubagentSession(transcriptRef)
	if !isSubagent {
		return agent.SubagentSessionLink{}, false
	}
	// Both IDs are interpolated into metadata paths by
	// SessionMetadataDirFromSessionID and TaskMetadataDir, neither of which
	// sanitizes. Enforce it here rather than trusting each implementation: this
	// is the one choke point every SubagentSessionResolver passes through, and
	// it mirrors the ValidateSessionID checks the hook dispatcher already
	// applies to IDs arriving from an agent.
	logCtx := logging.WithComponent(ctx, "lifecycle")
	if err := validation.ValidateAgentSessionID(link.ParentSessionID); err != nil {
		logging.Warn(logCtx, "ignoring subagent session link with invalid parent session ID",
			slog.String("error", err.Error()))
		return agent.SubagentSessionLink{}, false
	}
	if err := validation.ValidateToolUseID(link.ToolUseID); err != nil {
		logging.Warn(logCtx, "ignoring subagent session link with invalid tool use ID",
			slog.String("error", err.Error()))
		return agent.SubagentSessionLink{}, false
	}
	// An empty tool-use ID passes ValidateToolUseID (the field is optional
	// elsewhere) but cannot name a task directory here.
	if link.ToolUseID == "" {
		logging.Warn(logCtx, "ignoring subagent session link with empty tool use ID")
		return agent.SubagentSessionLink{}, false
	}
	logging.Debug(logCtx, "resolved subagent session",
		slog.String("parent_session_id", link.ParentSessionID),
		slog.String("tool_use_id", link.ToolUseID),
		slog.String("subagent_type", link.SubagentType))
	return link, true
}

// subagentSessionStep carries the turn-end inputs needed to record a detached
// subagent session as a task record on its parent.
type subagentSessionStep struct {
	link          agent.SubagentSessionLink
	sessionID     string
	event         *agent.Event
	transcriptRef string
	modifiedFiles []string
	newFiles      []string
	deletedFiles  []string
	turnUsage     *agent.TokenUsage
	ag            agent.Agent
	strat         *strategy.ManualCommitStrategy
}

// saveSubagentSessionTaskStep writes a subagent session's turn as a COMPLETED
// task record on its parent session (created on completion — a Worker's launch
// fires no hook that could stub a record, so its turn-end is the first point a
// record can exist).
//
// The record is keyed by the parent's session and tool-use ID, so the
// subagent's files land in the parent's FilesTouched and condensation
// materializes its transcript with the parent's next checkpoint. The
// subagent's own session ID doubles as the agent ID; the declared transcript
// path is the Worker session's transcript, known here at attribution time —
// if it is gone by condensation, the materializer records it unavailable.
//
// The record also carries the Worker's token usage. Each turn adds its own
// usage, scoped to the turn's transcript slice, and only the Stop that ends
// the Worker's active turn adds it, so a turn condensed into one checkpoint is
// never counted again by a later one. The same usage is credited to the
// parent's subagent total, and none of it lands on the Worker's own session
// total.
func saveSubagentSessionTaskStep(ctx context.Context, step subagentSessionStep) error {
	logCtx := logging.WithComponent(ctx, "lifecycle")
	logging.Info(logCtx, "recording subagent session as task record",
		slog.String("subagent_session_id", step.sessionID),
		slog.String("parent_session_id", step.link.ParentSessionID),
		slog.String("tool_use_id", step.link.ToolUseID),
		slog.Int("modified_files", len(step.modifiedFiles)),
		slog.Int("new_files", len(step.newFiles)),
		slog.Int("deleted_files", len(step.deletedFiles)))

	// The parent may not have any session state yet when its Worker finishes
	// first.
	if err := step.strat.EnsureSessionExists(ctx, step.link.ParentSessionID, step.ag.Type()); err != nil {
		return fmt.Errorf("failed to ensure parent session state: %w", err)
	}

	// Retire the subagent's own session the same way an ordinary turn-end does,
	// so its phase and pre-prompt state do not linger as an active session.
	// Ending it first is what claims the turn's usage: a repeated Stop finds
	// the Worker already IDLE and adds none.
	var turnUsage *agent.TokenUsage
	if transitionSessionTurnEnd(ctx, step.sessionID, step.ag.Type(), step.event, nil) {
		turnUsage = step.turnUsage
	}

	files := mergeUnique(mergeUnique(step.modifiedFiles, step.newFiles), step.deletedFiles)
	if err := strategy.UpsertCompletedTaskRecordTurn(ctx, step.link.ParentSessionID, session.TaskRecord{
		ToolUseID:              step.link.ToolUseID,
		AgentID:                step.sessionID,
		StartedAt:              time.Now(),
		SubagentType:           step.link.SubagentType,
		TaskDescription:        step.link.TaskDescription,
		DeclaredTranscriptPath: step.transcriptRef,
		Files:                  files,
		TokenUsage:             turnUsage,
	}); err != nil {
		return fmt.Errorf("failed to record subagent session task: %w", err)
	}

	if cleanupErr := CleanupPrePromptState(ctx, step.sessionID); cleanupErr != nil {
		logging.Warn(logCtx, "failed to cleanup pre-prompt state",
			slog.String("error", cleanupErr.Error()))
	}
	return nil
}

// --- Helper functions ---

// turnHasMidTurnCheckpoints reports whether a commit during this turn already
// condensed the session (TurnCheckpointIDs). That condensation consumed and
// released prompt.txt, and turn-end finalization rewrites those checkpoints'
// prompts from prompt.txt, so backfilling it with prompts recorded after the
// commit would replace the committed checkpoint's prompts with later ones. The
// next condensation extracts those later prompts from the transcript itself.
func turnHasMidTurnCheckpoints(ctx context.Context, sessionID string) bool {
	state, err := strategy.LoadSessionState(ctx, sessionID)
	if err != nil || state == nil {
		return false
	}
	return len(state.TurnCheckpointIDs) > 0
}

// resolveTranscriptOffset determines the transcript offset to use for parsing.
// Prefers pre-prompt state, falls back to session state.
func resolveTranscriptOffset(ctx context.Context, preState *PrePromptState, sessionID string) int {
	logCtx := logging.WithComponent(ctx, "lifecycle")
	if preState != nil && preState.TranscriptOffset > 0 {
		logging.Debug(logCtx, "pre-prompt state found, parsing transcript from offset",
			slog.Int("offset", preState.TranscriptOffset))
		return preState.TranscriptOffset
	}

	// Fall back to session state
	sessionState, loadErr := strategy.LoadSessionState(ctx, sessionID)
	if loadErr != nil {
		logging.Warn(logCtx, "failed to load session state",
			slog.String("error", loadErr.Error()))
		return 0
	}
	if sessionState != nil && sessionState.CheckpointTranscriptStart > 0 {
		logging.Debug(logCtx, "session state found, parsing transcript from offset",
			slog.Int("offset", sessionState.CheckpointTranscriptStart))
		return sessionState.CheckpointTranscriptStart
	}

	return 0
}

// recordCaptureDegraded persists (or clears) the capture-degraded timestamp on
// session state at turn end, so a failed or budget-breached status scan is
// visible in `entire status` instead of only in .entire/logs. A healthy turn
// clears it — the marker means "the LAST turn degraded", not "some turn once
// did". Skips the state write when nothing changes, which is the common case.
func recordCaptureDegraded(ctx context.Context, sessionID string, degraded bool) {
	mutErr := strategy.MutateSessionState(ctx, sessionID, func(state *strategy.SessionState) error {
		if !degraded && state.CaptureDegradedAt == nil {
			return strategy.ErrMutationSkip
		}
		state.CaptureDegradedAt = nil
		if degraded {
			now := time.Now().UTC()
			state.CaptureDegradedAt = &now
		}
		return nil
	})
	if mutErr != nil && !errors.Is(mutErr, strategy.ErrStateNotFound) {
		logging.Warn(logging.WithComponent(ctx, "lifecycle"), "failed to record capture degradation in session state",
			slog.String("error", mutErr.Error()))
	}
}

// transitionSessionTurnEnd transitions the session phase to IDLE and dispatches turn-end actions.
// agentType is the agent running this hook: its host's timeout bounds the
// finalize, while state.AgentType can be empty.
func transitionSessionTurnEnd(ctx context.Context, sessionID string, agentType types.AgentType, event *agent.Event, turnUsage *checkpointlessTurnUsage) (endedActiveTurn bool) {
	logCtx := logging.WithComponent(ctx, "lifecycle")
	var appendedSkillEvents []agent.SkillEvent
	wasActive := false
	mutErr := strategy.MutateSessionStateOnSaved(ctx, sessionID, func(state *strategy.SessionState) error {
		appendedSkillEvents = persistEventMetadataToState(event, state)
		// Only the Stop that ends the ACTIVE turn records its tokens. A
		// repeated, retried, or concurrent Stop for the same turn finds the
		// session already IDLE (this closure runs under the session lock), so
		// it adds nothing.
		wasActive = state.Phase.IsActive()
		// A ledger session records the agent's running total, so every Stop
		// can read it: a repeated one changes nothing.
		ledgerActive := strategy.ObserveTokenLedger(ctx, state)
		if !ledgerActive && turnUsage != nil && wasActive {
			strategy.ApplyTurnTokenUsage(state, turnUsage.usage, turnUsage.ledgerVersion)
		}
		if err := strategy.TransitionAndLog(ctx, state, session.EventTurnEnd, session.TransitionContext{}, session.NoOpActionHandler{}); err != nil {
			logging.Warn(logCtx, "turn-end transition failed",
				slog.String("error", err.Error()))
		}
		// HandleTurnEnd mutates state in-place; the outer MutateSessionState
		// save flushes those changes. Any reentrant MutateSessionState calls
		// it makes on this session ID share this state pointer via the gate —
		// and any post-save effect they register is flushed by this frame.
		strat := GetStrategy(ctx)
		// The turn-end finalize extracts skill events from the full transcript
		// and appends the new ones to state.SkillEvents — snapshot its growth
		// so those events reach telemetry alongside the hook-provided ones.
		skillEventsBefore := len(state.SkillEvents)
		if err := strat.HandleTurnEnd(ctx, state, turnEndFinalizeDeadline(agentType)); err != nil {
			logging.Warn(logCtx, "turn-end action dispatch failed",
				slog.String("error", err.Error()))
		}
		// Guarded rather than sliced blind: nothing shortens SkillEvents today,
		// but a future path that rewrote or trimmed the list would turn this
		// into a panic in a hook.
		if len(state.SkillEvents) > skillEventsBefore {
			appendedSkillEvents = append(appendedSkillEvents, state.SkillEvents[skillEventsBefore:]...)
		}
		return nil
	}, func() {
		strategy.EmitSkillInvocationTelemetry(ctx, appendedSkillEvents)
	})
	if mutErr != nil && !errors.Is(mutErr, strategy.ErrStateNotFound) {
		logging.Warn(logCtx, "failed to update session phase on turn end",
			slog.String("error", mutErr.Error()))
	}
	// The closure's changes count only once they are saved.
	endedActiveTurn = wasActive && mutErr == nil
	if turnUsage != nil && turnUsage.usage != nil && !endedActiveTurn {
		// This is the only path that records a checkpoint-less turn's tokens,
		// so name why they were not: no state to attribute them to, a failed
		// write, or no active turn to end.
		switch {
		case errors.Is(mutErr, strategy.ErrStateNotFound):
			logging.Warn(logCtx, "session state already removed; token usage for checkpoint-less turn not recorded",
				slog.String("session_id", sessionID),
				slog.Int("input_tokens", turnUsage.usage.InputTokens),
				slog.Int("output_tokens", turnUsage.usage.OutputTokens))
		case mutErr != nil:
			logging.Warn(logCtx, "failed to record token usage for checkpoint-less turn",
				slog.String("session_id", sessionID),
				slog.String("error", mutErr.Error()))
		default:
			// Either an earlier Stop already ended this turn, or no TurnStart
			// was recorded for it. The two look alike here, and with no turn
			// start there is no offset to scope the usage to, so neither
			// records it.
			logging.Info(logCtx, "no active turn to end; token usage for checkpoint-less turn not recorded",
				slog.String("session_id", sessionID))
		}
	}
	return endedActiveTurn
}

// checkpointlessTurnUsage is the token usage of a turn that ends without a
// step, for transitionSessionTurnEnd to record when it ends the turn.
// ledgerVersion is the subagent ledger version the usage was computed
// against (Codex), or nil.
type checkpointlessTurnUsage struct {
	usage         *agent.TokenUsage
	ledgerVersion *uint64
}

// sessionEndedAt resolves the EndedAt stamp for a session being finalized under
// the given policy. endedWhenLastSeen falls back through the state's own record
// of activity and never yields a zero time: an unknown last-seen is stamped now,
// which is what the old unconditional behavior did anyway.
func sessionEndedAt(state *strategy.SessionState, when endedAtPolicy) time.Time {
	if when == endedWhenLastSeen {
		if state.LastInteractionTime != nil && !state.LastInteractionTime.IsZero() {
			return *state.LastInteractionTime
		}
		if !state.StartedAt.IsZero() {
			return state.StartedAt
		}
	}
	return time.Now()
}

// endedAtPolicy selects the timestamp written to SessionState.EndedAt.
type endedAtPolicy int

const (
	// endedNow stamps the current time: the session is ending as we watch it,
	// driven by its own session-end hook or by `entire session stop`.
	endedNow endedAtPolicy = iota

	// endedWhenLastSeen stamps the session's last known activity instead, for
	// finalizations that discover an end that already happened. The exited-owner
	// sweep is the case: the agent quit at some unknown earlier point, and since
	// the sweep covers IDLE and state files live for StaleSessionThreshold, the
	// first run after an upgrade can finalize sessions abandoned days ago.
	//
	// Stamping "now" on those dates a week-old session to today, which floats it
	// above genuinely recent work in the `entire session resume` picker
	// (sessionLastActiveTime prefers EndedAt) and makes `entire session info`
	// report it as just-ended. Only display and ordering read the value — nothing
	// keys retention off it — so the older, truer timestamp is strictly better.
	endedWhenLastSeen
)

// markSessionEnded transitions the session to ENDED phase via the state machine.
// If event is non-nil, hook-provided metrics are persisted to state before saving.
// markSessionEnded fires the SessionStop transition (PhaseEnded + EndedAt) under
// the session-state lock. When guard is non-nil and returns false on the
// freshly-loaded state, the transition is skipped — callers use it to
// re-validate a precondition that may have changed since their snapshot (the
// exited-session sweep re-checks OwnerExited under the lock so it never ends a
// session a concurrent turn just revived). It reports whether the session was
// actually ended.
func markSessionEnded(ctx context.Context, event *agent.Event, sessionID string, guard func(*strategy.SessionState) bool, when endedAtPolicy) (ended bool, err error) {
	var appendedSkillEvents []agent.SkillEvent
	intentRoot, intentRootErr := paths.WorktreeRoot(ctx)
	intentOn := intentRootErr == nil && sessionIntentSendingOn(ctx)
	spawnIntentSender := false
	mutErr := strategy.MutateSessionStateOnSaved(ctx, sessionID, func(state *strategy.SessionState) error {
		if guard != nil && !guard(state) {
			return strategy.ErrMutationSkip
		}
		if event != nil {
			appendedSkillEvents = persistEventMetadataToState(event, state)
		}
		// Resolved before the transition, which is not a read-only step: the
		// SessionStop edge carries ActionUpdateLastInteraction and stamps
		// LastInteractionTime with now — exactly the value endedWhenLastSeen
		// needs, so reading it afterwards always yields "now".
		endedAt := sessionEndedAt(state, when)
		// A last reading: an agent can write usage after its final Stop, and
		// an ended session may never be read again. Copilot can append its
		// last call's usage only after this hook returns; the session's next
		// reading (a resume's turn start) counts it.
		strategy.ObserveTokenLedger(ctx, state)
		if transErr := strategy.TransitionAndLog(ctx, state, session.EventSessionStop, session.TransitionContext{}, session.NoOpActionHandler{}); transErr != nil {
			logging.Warn(logging.WithComponent(ctx, "lifecycle"), "session stop transition failed",
				slog.String("error", transErr.Error()))
		}
		state.EndedAt = &endedAt
		if prepareErr := strategy.PrepareSessionEndCondensation(ctx, state); prepareErr != nil {
			logging.Warn(logging.WithComponent(ctx, "lifecycle"), "failed to prepare session-end condensation",
				slog.String("session_id", sessionID),
				slog.String("error", prepareErr.Error()))
		}
		// Every end path (hook, session stop, sweep, doctor) records the
		// intent's end in this save: saved apart, a listing in between could
		// clear the ended state as an orphan and lose the end. Its time is
		// when Entire learned of the end, even when the session end itself is
		// backdated to when the session was last seen.
		if intentRootErr == nil {
			_, spawnIntentSender = endSessionIntentState(state, time.Now(), intentOn && sessionIntentHome(state, intentRoot))
		}
		ended = true
		return nil
	}, func() {
		strategy.EmitSkillInvocationTelemetry(ctx, appendedSkillEvents)
		if spawnIntentSender {
			sessionIntentSpawn(intentRoot, sessionID)
		}
	})
	if errors.Is(mutErr, strategy.ErrStateNotFound) || errors.Is(mutErr, strategy.ErrMutationSkip) {
		return false, nil
	}
	if mutErr != nil {
		return false, fmt.Errorf("failed to save session state: %w", mutErr)
	}
	return ended, nil
}

// computeOutOfBandTokenUsage returns the turn's token delta for
// OutOfBandTokenSource agents (e.g. Antigravity, whose only token surface is
// the title/statusline pipe captured by the title-tee shim, and Factory AI
// Droid, which keeps a running total beside its transcript): current
// cumulative totals minus the TurnStart baseline stored in PrePromptState.
// Returns nil for other agents, on error (logged), or when no data exists.
func computeOutOfBandTokenUsage(ctx context.Context, ag agent.Agent, sessionID, sessionRef string, preState *PrePromptState) *agent.TokenUsage {
	src, ok := agent.AsOutOfBandTokenSource(ag)
	if !ok {
		return nil
	}
	var baseline json.RawMessage
	if preState != nil {
		baseline = preState.TokenBaseline
	}
	// A missing baseline means count-from-zero, which is only legitimate on
	// the session's first tracked turn (no snapshot existed yet). Mid-session
	// — after earlier turns already accumulated deltas — it means the
	// PrePromptState was lost or corrupt: counting from zero would return
	// session-cumulative totals and ApplyTurnTokenUsage would re-add
	// tokens the earlier turns already recorded. Degrade to no-data instead.
	if len(baseline) == 0 {
		if state, stateErr := strategy.LoadSessionState(ctx, sessionID); stateErr == nil &&
			state != nil && state.TokenUsage != nil && state.TokenUsage.APICallCount > 0 {
			logging.Warn(logging.WithComponent(ctx, "lifecycle"),
				"out-of-band token baseline missing mid-session; skipping this turn's token delta to avoid double counting",
				slog.String("session_id", sessionID))
			return nil
		}
	}
	oobUsage, oobErr := src.CalculateTokenUsageSince(ctx, sessionID, sessionRef, baseline)
	if oobErr != nil {
		logging.Warn(logging.WithComponent(ctx, "lifecycle"), "failed to compute out-of-band token usage",
			slog.String("error", oobErr.Error()))
		return nil
	}
	return oobUsage
}

// shouldSuppressConditionalTurnStart reports whether a conditional TurnStart
// (Event.SuppressIfSessionActive, set by agents whose per-invocation hooks
// can't tell a follow-up model call from a resumed turn) must be dropped. Only
// a genuinely mid-turn session suppresses it — an idle/ended/condensed/absent
// session means the prior turn finished, so a new or resumed turn should be
// tracked. A crashed session (killed before its Stop hook fired) must NOT
// suppress — otherwise every resume of a crashed conversation would run
// untracked and uninitialized, computing its TurnEnd delta against the stale
// crashed-turn baseline. Crash detection is two-tier: OwnerExited catches a
// dead owner process immediately (PID liveness), and IsStuckActive covers the
// cases liveness can't see (no recorded owner, cross-host state) after
// session.StuckActiveThreshold of silence.
func shouldSuppressConditionalTurnStart(event *agent.Event, state *strategy.SessionState) bool {
	return event.SuppressIfSessionActive && state != nil && state.Phase.IsActive() &&
		!state.IsStuckActive() && !state.OwnerExited()
}

// logFileChanges logs the files modified, created, and deleted during a session.
func logFileChanges(ctx context.Context, modified, newFiles, deleted []string) {
	logCtx := logging.WithComponent(ctx, "lifecycle")
	logging.Debug(logCtx, "files changed during session",
		slog.Int("modified", len(modified)),
		slog.Int("new", len(newFiles)),
		slog.Int("deleted", len(deleted)))
}

// persistEventMetadataToState returns the skill events newly appended to
// state so callers can forward them to telemetry AFTER their surrounding
// MutateSessionState closure releases the session gate — settings load and
// detached-process spawn must never run while the lock is held.
func persistEventMetadataToState(event *agent.Event, state *strategy.SessionState) []agent.SkillEvent {
	// Update ModelName if provided (model is known by turn-end even on first turn)
	if event.Model != "" {
		state.ModelName = event.Model
	}
	appendedSkillEvents := appendEventSkillEventsToState(event, state)

	// Persist hook-provided session metrics (e.g., from Cursor hooks)
	if event.DurationMs > 0 {
		state.SessionDurationMs = event.DurationMs
	}
	// Use hook-reported turn count if available (take max); otherwise
	// increment on each TurnEnd event to count turns ourselves.
	prevTurnCount := state.SessionTurnCount
	if event.TurnCount > 0 {
		if event.TurnCount > state.SessionTurnCount {
			state.SessionTurnCount = event.TurnCount
		}
	} else if event.Type == agent.TurnEnd {
		state.SessionTurnCount++
	}
	// Deferred checkpoint-window reset: the first time the turn count actually
	// advances after a checkpoint was written, re-anchor the window base to the
	// count from before this turn so the current turn becomes the first prompt of
	// the new window. Gate on a real advance (not just a TurnEnd / non-zero
	// TurnCount) so a repeated or stale hook reporting the same cumulative count
	// doesn't re-anchor early — that would make a later back-to-back checkpoint
	// report 1 instead of matching the prior count.
	if state.SessionTurnCount > prevTurnCount && state.PromptWindowResetPending {
		state.PromptWindowBase = prevTurnCount
		state.PromptWindowResetPending = false
	}
	if event.ContextTokens > 0 {
		state.ContextTokens = event.ContextTokens
	}
	if event.ContextWindowSize > 0 {
		state.ContextWindowSize = event.ContextWindowSize
	}
	return appendedSkillEvents
}

// appendEventSkillEventsToState appends the event's hook-provided skill events
// to state and returns those that were actually appended (nil when nothing
// changed) so callers can forward exactly the new ones to telemetry. Dedupe
// lives in strategy.AppendNewSkillEvents, shared with the transcript-extraction
// paths — hook-driven and extracted events land in one list, so they must agree
// on what counts as already recorded.
func appendEventSkillEventsToState(event *agent.Event, state *strategy.SessionState) []agent.SkillEvent {
	if event == nil {
		return nil
	}
	return strategy.AppendNewSkillEvents(state, event.SkillEvents)
}

// envAdoptionSpec carries the kind-specific bits of env-driven session
// tagging. The shared scaffolding (idempotence guard, SESSION/AGENT/
// STARTING_SHA gates) lives in tryAdoptEnv; apply runs only after the gates
// pass and is responsible for decoding the kind-specific payload, mutating
// state.Kind and the related fields, and emitting the success log.
type envAdoptionSpec struct {
	kindLabel      string // "review" or "investigate" — log prefix
	envSession     string
	envAgent       string
	envStartingSHA string
	apply          func(ctx context.Context, state *session.State, expectedAgent string)
}

// tryAdoptEnv runs the shared env-adoption protocol for a launched-agent
// process and delegates kind-specific decode/apply to spec.apply.
//
// The protocol:
//  1. If state.Kind is already set, do nothing — adoption is idempotent
//     across turns, and a session is review OR investigate, not both.
//  2. envSession must be "1". `entire review` / `entire investigate` set
//     this on the spawned agent process; the lifecycle hook (a child of
//     the agent) inherits it naturally.
//  3. envAgent must match the hook's agent — protects against stale env
//     vars inherited from a parent shell or a nested invocation.
//  4. envStartingSHA must match the session's BaseCommit — protects
//     against env vars surviving a commit boundary.
//
// All failures log at debug/warn and leave state untagged.
//
// Trust model: this gate (env-present + agent-match + SHA-match) treats
// the parent process environment as trusted. The CLI never exports these
// vars to a user shell — they exist only on the in-process env of agents
// spawned by `entire review` / `entire investigate` themselves, plus the
// lifecycle hook (a child of that agent) which inherits them naturally.
// A user who manually `export`s ENTIRE_REVIEW_AGENT=<their-agent> and
// ENTIRE_REVIEW_STARTING_SHA=<HEAD-sha> before launching an agent COULD
// forge a review-tagged session; that is considered out-of-scope for the
// adoption guard. The SHA gate also self-invalidates on the next commit
// (BaseCommit changes), so a stale-env forgery cannot persist across a
// commit boundary even if it succeeded once.
func tryAdoptEnv(ctx context.Context, state *session.State, expectedAgent string, spec envAdoptionSpec) {
	if state.Kind != "" {
		return
	}
	if envSession := os.Getenv(spec.envSession); envSession != "1" {
		logging.Debug(ctx, spec.kindLabel+" env adoption skipped: "+spec.envSession+" is not \"1\"",
			slog.String("expected_agent", expectedAgent),
			slog.String("observed_value", envSession))
		return
	}
	envAgent := os.Getenv(spec.envAgent)
	if envAgent != expectedAgent {
		logging.Warn(ctx, spec.kindLabel+" env adoption skipped: agent mismatch",
			slog.String("env_agent", envAgent),
			slog.String("hook_agent", expectedAgent))
		return
	}
	startingSHA := os.Getenv(spec.envStartingSHA)
	if startingSHA == "" || state.BaseCommit == "" || startingSHA != state.BaseCommit {
		logging.Warn(ctx, spec.kindLabel+" env adoption skipped: starting SHA mismatch",
			slog.String("env_starting_sha", startingSHA),
			slog.String("state_base_commit", state.BaseCommit))
		return
	}
	spec.apply(ctx, state, envAgent)
}

// sessionKindLabelReview is the human label for a review session, shared by
// env adoption and the trail resume summary.
const sessionKindLabelReview = "review"

// adoptReviewEnv tags the session as a review session when ENTIRE_REVIEW_*
// env vars are present on the current process.
func adoptReviewEnv(ctx context.Context, state *session.State, expectedAgent string) {
	tryAdoptEnv(ctx, state, expectedAgent, envAdoptionSpec{
		kindLabel:      sessionKindLabelReview,
		envSession:     review.EnvSession,
		envAgent:       review.EnvAgent,
		envStartingSHA: review.EnvStartingSHA,
		apply: func(ctx context.Context, state *session.State, envAgent string) {
			skills, err := review.DecodeSkills(os.Getenv(review.EnvSkills))
			if err != nil {
				logging.Warn(ctx, "review env adoption failed: invalid skills JSON",
					slog.String("err", err.Error()))
				return
			}
			state.Kind = session.KindAgentReview
			state.ReviewSkills = skills
			state.ReviewPrompt = os.Getenv(review.EnvPrompt)
			logging.Debug(ctx, "adopted review env",
				slog.String("agent", envAgent),
				slog.Int("skill_count", len(skills)))
		},
	})
}

// adoptInvestigateEnv tags the session as an investigation session when
// ENTIRE_INVESTIGATE_* env vars are present on the current process.
//
// Adoption ordering: adoptReviewEnv runs first; if both env families are
// somehow set on the same process, review wins. Production strips
// ENTIRE_REVIEW_* in AppendInvestigateEnv before spawning each per-turn
// agent process, so this conflict cannot happen for fresh investigate spawns
// — but tryAdoptEnv's short-circuit on state.Kind != "" makes the conflict
// harmless if it ever arises.
func adoptInvestigateEnv(ctx context.Context, state *session.State, expectedAgent string) {
	tryAdoptEnv(ctx, state, expectedAgent, envAdoptionSpec{
		kindLabel:      "investigate",
		envSession:     provenance.InvestigateSession,
		envAgent:       provenance.InvestigateAgent,
		envStartingSHA: provenance.InvestigateStartingSHA,
		apply: func(ctx context.Context, state *session.State, envAgent string) {
			runID := os.Getenv(provenance.InvestigateRunID)
			// Reject empty or malformed RunID — downstream condensation joins
			// session metadata by run ID, and tagging a session with no/invalid
			// ID would leak into checkpoint metadata as junk data.
			if !provenance.IsValidRunID(runID) {
				logging.Warn(ctx, "investigate env adoption skipped: invalid run id",
					slog.String("env_run_id", runID))
				return
			}
			state.Kind = session.KindAgentInvestigate
			state.InvestigateRunID = runID
			state.InvestigateTopic = os.Getenv(provenance.InvestigateTopic)
			logging.Debug(ctx, "adopted investigate env",
				slog.String("agent", envAgent),
				slog.String("run_id", state.InvestigateRunID))
		},
	})
}

// adoptRemoteSessionEnv records the Claude Code cloud session this session
// runs in (CLAUDE_CODE_REMOTE_SESSION_ID and the owner kind), once: the first
// value wins, so a resumed or teleported session keeps the identity of the
// run that started it. Unlike tryAdoptEnv it ignores state.Kind, so cloud
// review and investigate sessions are recorded too.
//
// Claude Code only, and only while the session is unowned or Claude's
// (TurnStart bypasses the owner filter): another agent launched in a cloud VM
// does not inherit Claude's identity. Env values are never logged.
func adoptRemoteSessionEnv(ctx context.Context, state *session.State, hookAgent types.AgentType, sessionID string) {
	if state.RemoteSession != nil || hookAgent != agent.AgentTypeClaudeCode {
		return
	}
	if state.AgentType != "" && state.AgentType != hookAgent {
		return
	}
	identity, err := cloudsession.ClaudeCloudIdentity(sessionID)
	if errors.Is(err, cloudsession.ErrNotCloud) {
		return
	}
	if err != nil {
		logging.Debug(ctx, "remote session not recorded", slog.String("reason", err.Error()))
		return
	}
	state.RemoteSession = &checkpoint.RemoteSession{
		Provider:  identity.Provider,
		SessionID: identity.SessionID,
		OwnerKind: identity.OwnerKind,
	}
	logging.Debug(ctx, "remote session recorded", slog.String("owner_kind", identity.OwnerKind))
}

// turnEditedPaths returns the files this turn's main transcript says the
// agent edited, as recorded (usually absolute). Subagent transcripts are left
// out: a subagent's edits in its own throwaway worktree belong to its task
// record (see strategy.SplitEditsByWorktree). Failures yield none.
func turnEditedPaths(ctx context.Context, ag agent.Agent, transcriptRef, sessionID string) []string {
	analyzer, ok := agent.AsTranscriptAnalyzer(ag)
	if !ok {
		return nil
	}
	preState, err := LoadPrePromptState(ctx, sessionID)
	if err != nil {
		preState = nil
	}
	files, _, err := analyzer.ExtractModifiedFilesFromOffset(ctx, transcriptRef, resolveTranscriptOffset(ctx, preState, sessionID))
	if err != nil {
		return nil
	}
	return files
}

// uncommittedEditsElsewhere keeps, of a turn's edits grouped by worktree, the
// files that still differ from that worktree's HEAD: the agent may already
// have committed them there mid-turn.
func uncommittedEditsElsewhere(ctx context.Context, byWorktree map[string][]string) map[string][]string {
	for root, rels := range byWorktree {
		if kept := filterToUncommittedFiles(ctx, rels, root); len(kept) > 0 {
			byWorktree[root] = kept
		} else {
			delete(byWorktree, root)
		}
	}
	if len(byWorktree) == 0 {
		return nil
	}
	return byWorktree
}
