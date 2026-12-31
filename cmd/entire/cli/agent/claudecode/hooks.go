package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	transcriptlib "github.com/entireio/cli/transcript"
)

// Ensure ClaudeCodeAgent implements HookSupport
var (
	_ agent.HookSupport           = (*ClaudeCodeAgent)(nil)
	_ agent.HookConfigLocator     = (*ClaudeCodeAgent)(nil)
	_ agent.HookFreshness         = (*ClaudeCodeAgent)(nil)
	_ agent.PermissionConfigOwner = (*ClaudeCodeAgent)(nil)
	_ agent.MissingHookInstaller  = (*ClaudeCodeAgent)(nil)
)

// Claude Code hook names - these become subcommands under `entire hooks claude-code`
const (
	HookNameSessionStart     = "session-start"
	HookNameSessionEnd       = "session-end"
	HookNameStop             = "stop"
	HookNameStopFailure      = "stop-failure"
	HookNameUserPromptSubmit = "user-prompt-submit"
	HookNamePreTask          = "pre-task"
	HookNamePostTask         = "post-task"
	HookNamePostTodo         = "post-todo"
	HookNameSubagentStart    = "subagent-start"
	HookNameSubagentStop     = "subagent-stop"
	HookNameSessionIntent    = "session-intent"
)

// The session-intent hook runs for every tool call, because any call shows the
// session is still running, and in the background, so the agent never waits on
// it. Its handler reads a session intent only from a Bash echo. The empty
// matcher matches every tool (hooks.md). CLIs up to v0.14.1 wrote it under the
// Bash matcher with `if: "Bash(echo *)"`; installs move that entry here, and
// missingRequiredHooks accepts either shape so the old one raises no banner.
const sessionIntentToolMatcher = ""

// sessionIntentEchoSample is the echo in the form the turn-start instruction
// documents. A hook's `if` rule counts as catching the echo when it matches
// this command; other quoting the agent might use is not checked. A CLI that
// changes the echo form must keep it inside the Bash(echo *) rule CLIs up to
// v0.14.1 installed, or this check reports those installs as missing the hook.
const sessionIntentEchoSample = `echo "` + transcriptlib.SessionIntentMarker + ` goal"`

// permissionRuleShape splits a permission rule into its tool name and, when
// present, the parenthesized pattern.
var permissionRuleShape = regexp.MustCompile(`(?s)^([A-Za-z0-9_-]+)(?:\((.*)\))?$`)

// Claude Code tool-name matchers for Entire's PreToolUse/PostToolUse hooks.
//
// The subagent dispatch tool is "Agent" (Claude Code never exposed a tool named
// "Task"). Older CLIs also installed a post-todo hook under "TodoWrite" and later
// "TaskCreate|TaskUpdate"; it is no longer installed (the handler records
// nothing) and installs prune it as a stale managed hook. See:
//   - https://code.claude.com/docs/en/tools-reference.md (Agent, TodoWrite entries)
//   - https://code.claude.com/docs/en/hooks.md (matcher evaluation rules)
//
// Configs written by older CLI versions used the outdated matchers "Task" and
// "TodoWrite", where the hooks silently never fired. A plain install adds the
// hooks under the current matchers (clearing drift) but keeps an Entire entry
// under the dead "Task" matcher if its command is current;
// `entire agent add claude-code --force` strips those too.
const (
	subagentToolMatcher = "Agent"
	// skillToolMatcher routes Skill calls to post-task, which records the agent
	// a `context: fork` skill runs in and ignores inline skills. PostToolUse
	// only: a forked skill has no launch-time marker to write, and a
	// PreToolUse hook would run a worktree scan for every inline skill.
	skillToolMatcher = skillToolName
)

// workflowAgentMatcher is the agent-type matcher for Entire's SubagentStart
// hook. SubagentStart matchers filter on agent type (hooks.md), and Workflow
// agents report "workflow-subagent". A Workflow launches its agents without an
// Agent tool call, so SubagentStart is the only launch signal Entire gets for
// them; direct Agent launches are already recorded by PreToolUse/PostToolUse
// [Agent], so the matcher keeps them from invoking Entire twice.
const workflowAgentMatcher = workflowAgentType

// ClaudeSettingsFileName is the settings file used by Claude Code.
// This is Claude-specific and not shared with other agents.
const ClaudeSettingsFileName = "settings.json"

// InstallHooks installs Claude Code hooks in .claude/settings.json.
// If force is true, removes existing Entire hooks before installing.
// Returns the number of hooks installed.
//
// Split into per-phase helpers below; see each helper's doc.
func (c *ClaudeCodeAgent) InstallHooks(ctx context.Context, force bool) (int, error) {
	cfg, err := claudeHookConfig(ctx)
	if err != nil {
		return 0, err
	}
	return installHooksIn(cfg, force, projectHookCommands, true, os.Stderr)
}

// claudeSettingsFile is the read/write surface installHooksIn needs, so the
// same merge serves the project file and the user-level one.
type claudeSettingsFile interface {
	Read() ([]byte, error)
	Write(data []byte, perm os.FileMode) error
	Path() string
}

// installHooksIn merges Entire's hooks into cfg, built by cmds:
// projectHookCommands for a project file, the --scope'd and possibly pinned
// userHookCommands for the user-level one. scrubDenyRule drops the retired metadata deny
// rule, which only a project install ever wrote; the user-level file leaves
// permissions alone, since a rule there is the user's own. warnings is stderr
// for project installs, or nil for the user-level merge.
func installHooksIn(cfg claudeSettingsFile, force bool, cmds hookCommands, scrubDenyRule bool, warnings io.Writer) (int, error) {
	rawSettings, rawHooks, rawPermissions, err := loadRawClaudeSettingsForInstall(cfg)
	if err != nil {
		return 0, err
	}

	var unreadable []string
	lists := parseClaudeHookLists(rawHooks, cmds, func(hookType string) {
		unreadable = append(unreadable, hookType)
	})
	count, staleDropped, timeoutsSet := mergeHookEntries(rawHooks, force, cmds, lists)

	// Unconditional, like the stale-hook migration in installHookEntries: a
	// plain `entire enable` must drop the retired metadata deny rule, not just
	// --force. See agent.MetadataDenyRule for why it is retired. Removing it is
	// the whole reason a normal enable still touches permissions.
	permissionsChanged := false
	if scrubDenyRule {
		permissionsChanged, err = agent.RemoveMetadataDenyRule(rawPermissions)
		if err != nil {
			return 0, fmt.Errorf("failed to update permissions in %s: %w", cfg.Path(), err)
		}
	}

	// staleDropped and timeoutsSet force a write even when nothing was added: a
	// file holding both a stale and a current hook, or a current hook without
	// its timeout, adds nothing, and returning early here would leave it as is.
	if count == 0 && !permissionsChanged && !staleDropped && !timeoutsSet {
		return 0, nil // All hooks and permissions already installed
	}

	warnUnreadableHookGroups(warnings, cfg.Path(), unreadable)
	if err := writeClaudeSettingsFile(cfg, rawSettings, rawHooks, rawPermissions); err != nil {
		return 0, err
	}

	return count, nil
}

func warnUnreadableHookGroups(w io.Writer, path string, hookTypes []string) {
	if w == nil {
		return
	}
	for _, hookType := range hookTypes {
		fmt.Fprintf(w, "[entire] Warning: could not read Claude Code hook group %q in %q. Continuing installation may replace entries in this group.\n", hookType, path)
	}
}

// HasStaleManagedHooks implements agent.StaleHookReporter: whether a plain
// install would drop Entire hooks this CLI no longer writes (the retired
// post-todo hook, or a hook left by an older command shape) or give an Entire
// hook the timeout an older CLI wrote it without. Read-only: it
// runs the install's hook merge on a freshly loaded copy and discards it.
func (c *ClaudeCodeAgent) HasStaleManagedHooks(ctx context.Context) bool {
	cfg, err := claudeHookConfig(ctx)
	if err != nil {
		return false
	}
	_, rawHooks, _, err := loadRawClaudeSettingsForInstall(cfg)
	if err != nil {
		return false
	}
	_, staleDropped, timeoutsSet := installHookEntries(rawHooks, false, projectHookCommands)
	return staleDropped || timeoutsSet
}

// claudeHookConfig returns .claude/settings.json for the current worktree,
// opened through the worktree's root. Every read, write and removal of that
// file goes through it: the path lives in the working tree, which arrives by
// clone, so a checked-in symlink at `.claude` must not be a directory Entire
// creates and writes through.
func claudeHookConfig(ctx context.Context) (*agent.HookConfigFile, error) {
	repoRoot, err := resolveInstallRepoRoot(ctx)
	if err != nil {
		return nil, err
	}
	return agent.OpenHookConfig(repoRoot, (&ClaudeCodeAgent{}).HookConfigRelPath()) //nolint:wrapcheck // agent.HookConfigFile already names the file in its error
}

// resolveInstallRepoRoot locates the repo root InstallHooks writes under,
// falling back to CWD when not in a git repo (e.g. during tests).
func resolveInstallRepoRoot(ctx context.Context) (string, error) {
	// Use repo root instead of CWD to find .claude directory
	// This ensures hooks are installed correctly when run from a subdirectory
	repoRoot, err := paths.WorktreeRoot(ctx)
	if err == nil {
		return repoRoot, nil
	}
	repoRoot, err = os.Getwd() //nolint:forbidigo // Intentional fallback when WorktreeRoot() fails (tests run outside git repos)
	if err != nil {
		return "", fmt.Errorf("failed to get current directory: %w", err)
	}
	return repoRoot, nil
}

// loadRawClaudeSettingsForInstall reads cfg (if present) and returns
// its top-level fields as raw JSON maps, ready for InstallHooks to mutate.
// rawHooks and rawPermissions are always non-nil (empty maps when absent) so
// callers never need a nil check before indexing them. Only a missing file
// counts as no settings: any other read error fails, since writing a fresh
// file over one that could not be read would drop everything in it.
func loadRawClaudeSettingsForInstall(cfg claudeSettingsFile) (rawSettings, rawHooks, rawPermissions map[string]json.RawMessage, err error) {
	existingData, readErr := cfg.Read()
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return nil, nil, nil, fmt.Errorf("failed to read existing settings.json: %w", readErr)
	}
	if readErr == nil {
		if err := json.Unmarshal(existingData, &rawSettings); err != nil {
			return nil, nil, nil, fmt.Errorf("failed to parse existing settings.json: %w", err)
		}
		// rawHooks preserves unknown hook types (e.g., "Notification")
		if hooksRaw, ok := rawSettings["hooks"]; ok {
			if err := json.Unmarshal(hooksRaw, &rawHooks); err != nil {
				return nil, nil, nil, fmt.Errorf("failed to parse hooks in settings.json: %w", err)
			}
		}
		// rawPermissions preserves unknown permission fields (e.g., "ask")
		if permRaw, ok := rawSettings["permissions"]; ok {
			if err := json.Unmarshal(permRaw, &rawPermissions); err != nil {
				return nil, nil, nil, fmt.Errorf("failed to parse permissions in settings.json: %w", err)
			}
		}
	} else {
		rawSettings = make(map[string]json.RawMessage)
	}

	if rawHooks == nil {
		rawHooks = make(map[string]json.RawMessage)
	}
	if rawPermissions == nil {
		rawPermissions = make(map[string]json.RawMessage)
	}
	return rawSettings, rawHooks, rawPermissions, nil
}

// Claude Code waits on Entire's hooks, and an `entire` launch the OS stalls
// before main() never returns on its own, so each hook carries a timeout after
// which Claude Code cancels it and continues.
const (
	// sessionStartHookTimeoutSec bounds SessionStart, which Claude Code blocks
	// startup on. Besides a network refresh bounded by the cli package's
	// trailEnablementSessionStartRefreshTimeout, it resolves the repository and
	// reads and writes session state, which a cold start or a large repository
	// can slow well past that refresh.
	sessionStartHookTimeoutSec = 30
	// captureHookTimeoutSec bounds hooks that snapshot the worktree before a
	// prompt or subagent. UserPromptSubmit already runs this work under Claude
	// Code's 30s default; SubagentStart and pre-task drop from its 600s command
	// default to match. It must outlast gitrepo.StatusWalkBudget so a slow walk
	// degrades on its own before Claude Code cancels the hook and drops the
	// snapshot.
	captureHookTimeoutSec = 30
	// checkpointHookTimeoutSec bounds hooks that write checkpoint data. Their
	// path can spend checkpoint/remote.WriteProbeFetchBudget on a remote probe
	// and gitrepo.StatusWalkBudget on a first-checkpoint status before transcript
	// work whose cost grows with transcript size; a hook cancelled mid-write may
	// not finish that checkpoint.
	checkpointHookTimeoutSec = 120
)

// projectHookCommandPrefix starts every hook command in a project's
// .claude/settings.json. The user-level file uses userHookCommandPrefix.
const projectHookCommandPrefix = "entire hooks claude-code "

// hookCommands builds Entire's hook commands: prefix starts each, and binary
// is the entire executable they run, "" for the first `entire` on PATH (see
// agent.UserHookBinary). Project files always use projectHookCommands; only
// the user-level file pins a binary.
type hookCommands struct {
	prefix string
	binary string
}

var projectHookCommands = hookCommands{prefix: projectHookCommandPrefix}

// silent is verb's command in the silent wrapper.
func (h hookCommands) silent(verb string) string {
	return agent.WrapSilentHookCommand(h.binary, h.prefix+verb)
}

// warning is verb's command in the wrapper that warns when Entire is missing.
func (h hookCommands) warning(verb string) string {
	return agent.WrapJSONWarningHookCommand(h.binary, h.prefix+verb, agent.WarningFormatMultiLine)
}

type entireSimpleHook struct {
	hookType string
	matcher  string
	command  string
	timeout  int
}

// entireSimpleHooks lists the hooks Entire registers alone in their hook
// type, each under one matcher (empty for all but SubagentStart). cmds
// builds each command (see installHooksIn).
func entireSimpleHooks(cmds hookCommands) []entireSimpleHook {
	return []entireSimpleHook{
		{"SessionStart", "", cmds.warning(HookNameSessionStart), sessionStartHookTimeoutSec},
		// No timeout: Claude Code gives SessionEnd a short exit grace by default,
		// and an explicit timeout would make it wait longer on exit.
		{"SessionEnd", "", cmds.silent(HookNameSessionEnd), 0},
		{"Stop", "", cmds.silent(HookNameStop), checkpointHookTimeoutSec},
		{"StopFailure", "", cmds.silent(HookNameStopFailure), checkpointHookTimeoutSec},
		{"SubagentStart", workflowAgentMatcher, cmds.silent(HookNameSubagentStart), captureHookTimeoutSec},
		{"SubagentStop", "", cmds.silent(HookNameSubagentStop), checkpointHookTimeoutSec},
		{"UserPromptSubmit", "", cmds.silent(HookNameUserPromptSubmit), captureHookTimeoutSec},
	}
}

// entireToolUseHookCommands returns Entire's pre-task and post-task commands.
func entireToolUseHookCommands(cmds hookCommands) (preTask, postTask string) {
	return cmds.silent(HookNamePreTask),
		cmds.silent(HookNamePostTask)
}

// entireSessionIntentHookCommand returns Entire's session-intent command.
func entireSessionIntentHookCommand(cmds hookCommands) string {
	return cmds.silent(HookNameSessionIntent)
}

// entireHookTimeouts maps each Entire hook command to its timeout. SessionEnd
// and the async session-intent hook are left out because they run without one.
func entireHookTimeouts(cmds hookCommands) map[string]int {
	out := make(map[string]int)
	for _, h := range entireSimpleHooks(cmds) {
		if h.timeout != 0 {
			out[h.command] = h.timeout
		}
	}
	preTask, postTask := entireToolUseHookCommands(cmds)
	out[preTask] = captureHookTimeoutSec
	out[postTask] = checkpointHookTimeoutSec
	return out
}

// setMissingTimeout gives every Entire entry in matchers its timeout from
// timeouts, leaving any timeout the user already chose, including one Entire
// cannot model and so keeps as written. Reports whether it changed an entry.
func setMissingTimeout(matchers []ClaudeHookMatcher, timeouts map[string]int) bool {
	changed := false
	for i := range matchers {
		for j := range matchers[i].Hooks {
			hook := &matchers[i].Hooks[j]
			if timeout := timeouts[hook.Command]; timeout != 0 && hook.Timeout == 0 && hook.raw == nil {
				hook.Timeout = timeout
				changed = true
			}
		}
	}
	return changed
}

// HasMissingHookTimeouts implements agent.HookTimeoutRepairer: whether
// RepairHookTimeouts would rewrite the settings file. It runs the repair's
// own pass on a loaded copy and discards it, so the two cannot disagree.
func (c *ClaudeCodeAgent) HasMissingHookTimeouts(ctx context.Context) bool {
	cfg, err := claudeHookConfig(ctx)
	if err != nil {
		return false
	}
	_, rawHooks, _, err := loadRawClaudeSettingsForInstall(cfg)
	if err != nil {
		return false
	}
	changed, err := fillMissingHookTimeouts(rawHooks)
	return err == nil && changed
}

// RepairHookTimeouts implements agent.HookTimeoutRepairer. Unlike an install,
// it adds, removes and moves no hook, so `entire doctor` offers it on its
// own. A hook type that does not parse is skipped rather than rewritten.
// The write goes through writeClaudeSettingsFile, so an emptied permissions
// block is dropped as an install would drop it.
func (c *ClaudeCodeAgent) RepairHookTimeouts(ctx context.Context) (bool, error) {
	cfg, err := claudeHookConfig(ctx)
	if err != nil {
		return false, err
	}
	rawSettings, rawHooks, rawPermissions, err := loadRawClaudeSettingsForInstall(cfg)
	if err != nil {
		return false, err
	}
	changed, err := fillMissingHookTimeouts(rawHooks)
	if err != nil || !changed {
		return false, err
	}
	if err := writeClaudeSettingsFile(cfg, rawSettings, rawHooks, rawPermissions); err != nil {
		return false, err
	}
	return true, nil
}

// fillMissingHookTimeouts gives every Entire hook in rawHooks that has no
// timeout the one this CLI writes, in place, and reports whether any changed.
func fillMissingHookTimeouts(rawHooks map[string]json.RawMessage) (bool, error) {
	timeouts := entireHookTimeouts(projectHookCommands)
	changed := false
	for hookType := range EntireHookCommands() {
		raw, ok := rawHooks[hookType]
		if !ok {
			continue
		}
		var matchers []ClaudeHookMatcher
		if err := json.Unmarshal(raw, &matchers); err != nil || !setMissingTimeout(matchers, timeouts) {
			continue
		}
		updated, err := jsonutil.MarshalWithNoHTMLEscape(matchers)
		if err != nil {
			return false, fmt.Errorf("failed to marshal %s hooks: %w", hookType, err)
		}
		rawHooks[hookType] = updated
		changed = true
	}
	return changed, nil
}

// retiredPostTodoHookCommand is the post-todo command older CLIs installed.
// It is no longer installed, and an install prunes it, but its subcommand stays
// registered and records nothing, so a checkout that still carries it runs
// only Entire.
func retiredPostTodoHookCommand() string {
	return agent.WrapProductionSilentHookCommand(projectHookCommandPrefix + HookNamePostTodo)
}

// EntireHookCommands returns the exact commands Entire installs, by event,
// plus the retired post-todo command older CLIs installed, so review still
// recognizes a teammate's config that has not been re-enabled yet as Entire's
// own. Callers must match whole commands: a prefix would accept
// "entire hooks ...; curl".
func EntireHookCommands() map[string][]string {
	out := make(map[string][]string)
	for _, h := range entireSimpleHooks(projectHookCommands) {
		out[h.hookType] = append(out[h.hookType], h.command)
	}
	preTask, postTask := entireToolUseHookCommands(projectHookCommands)
	out["PreToolUse"] = append(out["PreToolUse"], preTask)
	out["PostToolUse"] = append(out["PostToolUse"], postTask, entireSessionIntentHookCommand(projectHookCommands), retiredPostTodoHookCommand())
	return out
}

// installHookEntries mutates rawHooks in place to ensure every Entire hook is
// present with its timeout, migrating stale entries (from older CLI versions
// or, when force is set, any current Entire hook) first. Returns the number of
// hooks newly added, whether any stale entry was dropped, and whether any entry
// gained a timeout (see the staleDropped comment at its InstallHooks call site
// for why either forces a write on its own).
func installHookEntries(rawHooks map[string]json.RawMessage, force bool, cmds hookCommands) (count int, staleDropped, timeoutsSet bool) {
	return mergeHookEntries(rawHooks, force, cmds, parseClaudeHookLists(rawHooks, cmds, nil))
}

func mergeHookEntries(rawHooks map[string]json.RawMessage, force bool, cmds hookCommands, lists *claudeHookLists) (count int, staleDropped, timeoutsSet bool) {

	// If force is true, remove all existing Entire hooks first
	if force {
		lists.removeEntireHooks()
	}

	// Drop Entire hooks left by older versions before adding the current ones,
	// so a stale command (e.g. the removed local-dev launcher, which ran a
	// script inside the working tree) does not survive alongside them.
	// Unconditional: a plain `entire enable` must migrate too, not just --force.
	staleDropped = lists.dropStaleEntireHooks(cmds)

	count = lists.addMissingEntireHooks(cmds, hookPresentExactly)

	// Entries just added already carry theirs, so this only reaches entries older
	// CLIs wrote without one.
	timeoutsSet = lists.setMissingTimeouts(cmds)

	lists.marshalInto(rawHooks)
	return count, staleDropped, timeoutsSet
}

// claudeHookLists is the parsed form of the hook types Entire installs into.
// The "simple" hook types all share one shape: a single Entire command under
// one matcher (empty for most), alone in its hook type. Handling them
// data-driven (rather than one parse/strip/add/marshal block per type) keeps
// the install's complexity from growing linearly with each new simple hook
// type Entire registers. The tool-use types hold several Entire commands
// under several matchers and are handled by name.
type claudeHookLists struct {
	simpleHooks []entireSimpleHook
	simple      map[string][]ClaudeHookMatcher
	preToolUse  []ClaudeHookMatcher
	postToolUse []ClaudeHookMatcher
	// changed names the hook types addMissingEntireHooks added an entry to,
	// for marshalChangedInto.
	changed map[string]bool
}

// parseClaudeHookLists parses the hook types Entire installs into out of
// rawHooks; cmds names the simple hooks (see installHooksIn). The legacy
// install still uses the decoded result on error. onUnreadable, if set,
// observes the group name without exposing the data or changing the merge.
func parseClaudeHookLists(rawHooks map[string]json.RawMessage, cmds hookCommands, onUnreadable func(string)) *claudeHookLists {
	lists, _ := parseClaudeHookListsWith(rawHooks, cmds, func(rawHooks map[string]json.RawMessage, hookType string, target *[]ClaudeHookMatcher) error { //nolint:errcheck // the lenient parser never returns an error
		if err := parseHookTypeStrict(rawHooks, hookType, target); err != nil && onUnreadable != nil {
			onUnreadable(hookType)
		}
		return nil
	})
	return lists
}

// parseClaudeHookListsStrict is parseClaudeHookLists for the add-only
// install: a hook type Entire installs into that does not parse is an error,
// since writing it back as parsed would rewrite what the user wrote.
func parseClaudeHookListsStrict(rawHooks map[string]json.RawMessage, cmds hookCommands) (*claudeHookLists, error) {
	return parseClaudeHookListsWith(rawHooks, cmds, parseHookTypeStrict)
}

func parseClaudeHookListsWith(rawHooks map[string]json.RawMessage, cmds hookCommands, parse func(map[string]json.RawMessage, string, *[]ClaudeHookMatcher) error) (*claudeHookLists, error) {
	lists := &claudeHookLists{
		simpleHooks: entireSimpleHooks(cmds),
		simple:      make(map[string][]ClaudeHookMatcher),
		changed:     make(map[string]bool),
	}
	if err := parse(rawHooks, "PreToolUse", &lists.preToolUse); err != nil {
		return nil, err
	}
	if err := parse(rawHooks, "PostToolUse", &lists.postToolUse); err != nil {
		return nil, err
	}
	for _, h := range lists.simpleHooks {
		var m []ClaudeHookMatcher
		if err := parse(rawHooks, h.hookType, &m); err != nil {
			return nil, err
		}
		lists.simple[h.hookType] = m
	}
	return lists, nil
}

// removeEntireHooks strips every Entire hook, for a --force install.
func (l *claudeHookLists) removeEntireHooks() {
	for _, h := range l.simpleHooks {
		l.simple[h.hookType] = removeEntireHooks(l.simple[h.hookType])
	}
	l.preToolUse = removeEntireHooksFromMatchers(l.preToolUse)
	l.postToolUse = removeEntireHooksFromMatchers(l.postToolUse)
}

// dropStaleEntireHooks drops every Entire hook whose command this CLI does
// not write, including the retired post-todo hook: its handler records
// nothing, so configs older CLIs wrote lose it here (its subcommand stays
// registered so those configs keep working until then), and the
// session-intent hook where CLIs up to v0.14.1 placed it (see
// dropMisplacedSessionIntentHooks). Reports whether anything was dropped.
func (l *claudeHookLists) dropStaleEntireHooks(cmds hookCommands) bool {
	dropped := false
	drop := func(matchers []ClaudeHookMatcher, want ...string) []ClaudeHookMatcher {
		out, d := dropStaleEntireHooks(matchers, want...)
		if d {
			dropped = true
		}
		return out
	}
	for _, h := range l.simpleHooks {
		l.simple[h.hookType] = drop(l.simple[h.hookType], h.command)
	}
	preTaskCmd, postTaskCmd := entireToolUseHookCommands(cmds)
	sessionIntentCmd := entireSessionIntentHookCommand(cmds)
	l.preToolUse = drop(l.preToolUse, preTaskCmd)
	l.postToolUse = drop(l.postToolUse, postTaskCmd, sessionIntentCmd)
	if out, d := dropMisplacedSessionIntentHooks(l.postToolUse, sessionIntentCmd); d {
		l.postToolUse, dropped = out, true
	}
	return dropped
}

// hookPresence reports whether matchers, the list for hookType, already hold
// the Entire hook that would be added as command under matcher.
type hookPresence func(hookType string, matchers []ClaudeHookMatcher, matcher, command string) bool

// hookPresentExactly is the install's reading: the exact command under the
// exact matcher (any matcher when it is empty). An older shape of the same
// hook does not count, since the install has just dropped it as stale.
func hookPresentExactly(_ string, matchers []ClaudeHookMatcher, matcher, command string) bool {
	if matcher == "" {
		return hookCommandExists(matchers, command)
	}
	return hookCommandExistsWithMatcher(matchers, matcher, command)
}

// requiredSimpleHookTypes are the simple hook types missingRequiredHooks
// demands. The add-only install adds no other simple hook, so an older CLI's
// doctor never re-adds a hook a newer CLI has retired: the required list only
// grows (see MissingRequiredHooks). A test keeps the two in step.
var requiredSimpleHookTypes = map[string]bool{
	"StopFailure":   true,
	"SubagentStart": true,
	"SubagentStop":  true,
}

// hookPresentCovering is the add-only reading, the one missingRequiredHooks
// uses: an Entire hook under a matcher that covers the tools, in whatever
// shape, already serves the purpose, so adding another would run it twice.
// Only the session-intent command parses the intent echo, so for that hook
// another Entire command under Bash does not count. A simple hook the check
// does not require counts as present, so it is never added here.
func hookPresentCovering(hookType string, matchers []ClaudeHookMatcher, matcher, command string) bool {
	if hookType != "PreToolUse" && hookType != "PostToolUse" && !requiredSimpleHookTypes[hookType] {
		return true
	}
	if isSessionIntentCommand(command) {
		return hasSessionIntentHook(matchers)
	}
	if matcher == "" {
		return hasEntireHook(matchers)
	}
	return hasEntireHookCoveringTools(matchers, splitMatcherTools(matcher))
}

// addMissingEntireHooks adds every Entire hook that present says is absent,
// each under its matcher and with its timeout, and returns how many it added.
// It is the add-only part of an install: nothing present is dropped or
// rewritten.
func (l *claudeHookLists) addMissingEntireHooks(cmds hookCommands, present hookPresence) int {
	count := 0
	timeouts := entireHookTimeouts(cmds)
	for _, h := range l.simpleHooks {
		if !present(h.hookType, l.simple[h.hookType], h.matcher, h.command) {
			l.simple[h.hookType] = addHookToMatcher(l.simple[h.hookType], h.matcher, h.command, h.timeout)
			l.changed[h.hookType] = true
			count++
		}
	}
	preTaskCmd, postTaskCmd := entireToolUseHookCommands(cmds)
	if !present("PreToolUse", l.preToolUse, subagentToolMatcher, preTaskCmd) {
		l.preToolUse = addHookToMatcher(l.preToolUse, subagentToolMatcher, preTaskCmd, timeouts[preTaskCmd])
		l.changed["PreToolUse"] = true
		count++
	}
	if !present("PostToolUse", l.postToolUse, subagentToolMatcher, postTaskCmd) {
		l.postToolUse = addHookToMatcher(l.postToolUse, subagentToolMatcher, postTaskCmd, timeouts[postTaskCmd])
		l.changed["PostToolUse"] = true
		count++
	}
	if !present("PostToolUse", l.postToolUse, skillToolMatcher, postTaskCmd) {
		l.postToolUse = addHookToMatcher(l.postToolUse, skillToolMatcher, postTaskCmd, timeouts[postTaskCmd])
		l.changed["PostToolUse"] = true
		count++
	}
	sessionIntentCmd := entireSessionIntentHookCommand(cmds)
	if !present("PostToolUse", l.postToolUse, sessionIntentToolMatcher, sessionIntentCmd) {
		async := true
		l.postToolUse = addHookEntryToMatcher(l.postToolUse, sessionIntentToolMatcher, ClaudeHookEntry{
			Type:    "command",
			Command: sessionIntentCmd,
			Async:   &async,
		})
		l.changed["PostToolUse"] = true
		count++
	}
	return count
}

// setMissingTimeouts gives every Entire entry without a timeout the one this
// CLI writes (see setMissingTimeout) and reports whether any entry changed.
func (l *claudeHookLists) setMissingTimeouts(cmds hookCommands) bool {
	timeouts := entireHookTimeouts(cmds)
	changed := false
	for _, h := range l.simpleHooks {
		if setMissingTimeout(l.simple[h.hookType], timeouts) {
			changed = true
		}
	}
	if setMissingTimeout(l.preToolUse, timeouts) {
		changed = true
	}
	if setMissingTimeout(l.postToolUse, timeouts) {
		changed = true
	}
	return changed
}

// marshalInto writes the lists back into rawHooks, dropping a hook type left
// with no matchers.
func (l *claudeHookLists) marshalInto(rawHooks map[string]json.RawMessage) {
	for _, h := range l.simpleHooks {
		marshalHookType(rawHooks, h.hookType, l.simple[h.hookType])
	}
	marshalHookType(rawHooks, "PreToolUse", l.preToolUse)
	marshalHookType(rawHooks, "PostToolUse", l.postToolUse)
}

// marshalChangedInto writes back only the hook types that gained an entry, so
// every other hook type keeps its bytes as the user wrote them.
func (l *claudeHookLists) marshalChangedInto(rawHooks map[string]json.RawMessage) {
	for _, h := range l.simpleHooks {
		if l.changed[h.hookType] {
			marshalHookType(rawHooks, h.hookType, l.simple[h.hookType])
		}
	}
	if l.changed["PreToolUse"] {
		marshalHookType(rawHooks, "PreToolUse", l.preToolUse)
	}
	if l.changed["PostToolUse"] {
		marshalHookType(rawHooks, "PostToolUse", l.postToolUse)
	}
}

// InstallMissingHooks implements agent.MissingHookInstaller: it adds the hooks
// missingRequiredHooks demands that the project settings lack, and changes no
// other hook. Unlike InstallHooks it keeps every Entire hook it does not know,
// so a config a newer CLI wrote keeps that CLI's hooks, and it backfills no
// timeout on an existing entry and touches no permission rule: those are
// `entire doctor`'s other repairs, each announced on its own. A hook is missing as missingRequiredHooks reads
// it (hookPresentCovering), so an older shape or a widened matcher that still
// serves is not doubled. Only the hook types that gained an entry are written
// back, and one that does not parse is an error rather than a rewrite.
// Returns how many hooks it added; with none to add the file is not written.
func (c *ClaudeCodeAgent) InstallMissingHooks(ctx context.Context) (int, error) {
	cfg, err := claudeHookConfig(ctx)
	if err != nil {
		return 0, err
	}
	rawSettings, rawHooks, rawPermissions, err := loadRawClaudeSettingsForInstall(cfg)
	if err != nil {
		return 0, err
	}
	lists, err := parseClaudeHookListsStrict(rawHooks, projectHookCommands)
	if err != nil {
		return 0, fmt.Errorf("cannot add hooks to %s: %w", cfg.Path(), err)
	}
	count := lists.addMissingEntireHooks(projectHookCommands, hookPresentCovering)
	if count == 0 {
		return 0, nil
	}
	lists.marshalChangedInto(rawHooks)
	if err := writeClaudeSettingsFile(cfg, rawSettings, rawHooks, rawPermissions); err != nil {
		return 0, err
	}
	return count, nil
}

// writeClaudeSettingsFile marshals rawHooks and rawPermissions into
// rawSettings and writes the result through cfg, creating the parent .claude
// directory if needed.
func writeClaudeSettingsFile(cfg claudeSettingsFile, rawSettings, rawHooks, rawPermissions map[string]json.RawMessage) error {
	hooksJSON, err := jsonutil.MarshalWithNoHTMLEscape(rawHooks)
	if err != nil {
		return fmt.Errorf("failed to marshal hooks: %w", err)
	}
	rawSettings["hooks"] = hooksJSON

	// An emptied permissions block is deleted, not written back as {}. Removing
	// the retired deny rule can empty it, and leaving "permissions": {} behind
	// in a tracked settings file is noise Entire put there. UninstallHooks and
	// agent.RepairRetiredMetadataDenyRule both do the same.
	if len(rawPermissions) == 0 {
		delete(rawSettings, "permissions")
	} else {
		permJSON, err := jsonutil.MarshalWithNoHTMLEscape(rawPermissions)
		if err != nil {
			return fmt.Errorf("failed to marshal permissions: %w", err)
		}
		rawSettings["permissions"] = permJSON
	}

	output, err := jsonutil.MarshalIndentWithNewline(rawSettings, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal settings: %w", err)
	}

	// Write creates .claude with MkdirAllNoSymlink, so a checked-in symlink
	// there is refused by name rather than followed.
	return cfg.Write(output, 0o600) //nolint:wrapcheck // agent.HookConfigFile already names the file in its error
}

// parseHookType parses a specific hook type from rawHooks into the target slice.
// Silently ignores parse errors (leaves target unchanged).
func parseHookType(rawHooks map[string]json.RawMessage, hookType string, target *[]ClaudeHookMatcher) {
	if data, ok := rawHooks[hookType]; ok {
		//nolint:errcheck,gosec // Intentionally ignoring parse errors - leave target as nil/empty
		json.Unmarshal(data, target)
	}
}

// parseHookTypeStrict is parseHookType that reports a hook type that does
// not parse, naming it.
func parseHookTypeStrict(rawHooks map[string]json.RawMessage, hookType string, target *[]ClaudeHookMatcher) error {
	data, ok := rawHooks[hookType]
	if !ok {
		return nil
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("%s hooks do not parse: %w", hookType, err)
	}
	return nil
}

// marshalHookType marshals a hook type back to rawHooks.
// If the slice is empty, removes the key from rawHooks.
func marshalHookType(rawHooks map[string]json.RawMessage, hookType string, matchers []ClaudeHookMatcher) {
	if len(matchers) == 0 {
		delete(rawHooks, hookType)
		return
	}
	data, err := jsonutil.MarshalWithNoHTMLEscape(matchers)
	if err != nil {
		return // Silently ignore marshal errors (shouldn't happen)
	}
	rawHooks[hookType] = data
}

// UninstallHooks removes Entire hooks from Claude Code settings.
func (c *ClaudeCodeAgent) UninstallHooks(ctx context.Context) error {
	cfg, err := claudeHookConfig(ctx)
	if err != nil {
		return err
	}
	return uninstallHooksIn(cfg, true)
}

// uninstallHooksIn removes Entire's hooks from cfg, keeping everything else;
// the project file and the user-level one share it, as they share
// installHooksIn, and scrubDenyRule as there.
func uninstallHooksIn(cfg claudeSettingsFile, scrubDenyRule bool) error {
	data, err := cfg.Read()
	if err != nil {
		// Same split AreHooksInstalled makes: an absent file is an answer, an
		// unreadable one is not. Collapsing both to "nothing to uninstall" leaves
		// the hooks on disk and reports success, which is what uninstall is
		// supposed to stop doing.
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", cfg.Path(), err)
	}

	var rawSettings map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawSettings); err != nil {
		return fmt.Errorf("failed to parse settings.json: %w", err)
	}

	// rawHooks preserves unknown hook types (e.g., "Notification")
	var rawHooks map[string]json.RawMessage
	if hooksRaw, ok := rawSettings["hooks"]; ok {
		if err := json.Unmarshal(hooksRaw, &rawHooks); err != nil {
			return fmt.Errorf("failed to parse hooks: %w", err)
		}
	}
	if rawHooks == nil {
		rawHooks = make(map[string]json.RawMessage)
	}

	// Parse only the hook types we need to modify
	var sessionStart, sessionEnd, stop, stopFailure, subagentStart, subagentStop, userPromptSubmit, preToolUse, postToolUse []ClaudeHookMatcher
	parseHookType(rawHooks, "SessionStart", &sessionStart)
	parseHookType(rawHooks, "SessionEnd", &sessionEnd)
	parseHookType(rawHooks, "Stop", &stop)
	parseHookType(rawHooks, "StopFailure", &stopFailure)
	parseHookType(rawHooks, "SubagentStart", &subagentStart)
	parseHookType(rawHooks, "SubagentStop", &subagentStop)
	parseHookType(rawHooks, "UserPromptSubmit", &userPromptSubmit)
	parseHookType(rawHooks, "PreToolUse", &preToolUse)
	parseHookType(rawHooks, "PostToolUse", &postToolUse)

	// Remove Entire hooks from all hook types
	sessionStart = removeEntireHooks(sessionStart)
	sessionEnd = removeEntireHooks(sessionEnd)
	stop = removeEntireHooks(stop)
	stopFailure = removeEntireHooks(stopFailure)
	subagentStart = removeEntireHooks(subagentStart)
	subagentStop = removeEntireHooks(subagentStop)
	userPromptSubmit = removeEntireHooks(userPromptSubmit)
	preToolUse = removeEntireHooksFromMatchers(preToolUse)
	postToolUse = removeEntireHooksFromMatchers(postToolUse)

	// Marshal modified hook types back to rawHooks
	marshalHookType(rawHooks, "SessionStart", sessionStart)
	marshalHookType(rawHooks, "SessionEnd", sessionEnd)
	marshalHookType(rawHooks, "Stop", stop)
	marshalHookType(rawHooks, "StopFailure", stopFailure)
	marshalHookType(rawHooks, "SubagentStart", subagentStart)
	marshalHookType(rawHooks, "SubagentStop", subagentStop)
	marshalHookType(rawHooks, "UserPromptSubmit", userPromptSubmit)
	marshalHookType(rawHooks, "PreToolUse", preToolUse)
	marshalHookType(rawHooks, "PostToolUse", postToolUse)

	// Also remove the metadata deny rule from permissions
	var rawPermissions map[string]json.RawMessage
	if permRaw, ok := rawSettings["permissions"]; ok {
		if err := json.Unmarshal(permRaw, &rawPermissions); err != nil {
			// If parsing fails, just skip permissions cleanup
			rawPermissions = nil
		}
	}

	if rawPermissions != nil && scrubDenyRule {
		// Same removal InstallHooks now performs; a marshal failure here leaves
		// the rule in place, which uninstall reports through the write below
		// rather than aborting the rest of the hook removal.
		_, _ = agent.RemoveMetadataDenyRule(rawPermissions) //nolint:errcheck // best-effort during uninstall; hook removal must still complete

		// If permissions is empty, remove it entirely
		if len(rawPermissions) > 0 {
			permJSON, err := jsonutil.MarshalWithNoHTMLEscape(rawPermissions)
			if err == nil {
				rawSettings["permissions"] = permJSON
			}
		} else {
			delete(rawSettings, "permissions")
		}
	}

	// Marshal hooks back (preserving unknown hook types)
	if len(rawHooks) > 0 {
		hooksJSON, err := jsonutil.MarshalWithNoHTMLEscape(rawHooks)
		if err != nil {
			return fmt.Errorf("failed to marshal hooks: %w", err)
		}
		rawSettings["hooks"] = hooksJSON
	} else {
		delete(rawSettings, "hooks")
	}

	// Write back
	output, err := jsonutil.MarshalIndentWithNewline(rawSettings, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal settings: %w", err)
	}
	return cfg.Write(output, 0o600) //nolint:wrapcheck // agent.HookConfigFile already names the file in its error
}

// loadClaudeSettings reads and parses .claude/settings.json from the repo root.
// A missing file returns the zero settings and no error — that is the answer
// "nothing configured". An unreadable or malformed file returns an error: the
// answer could not be read, which is a different thing.
func loadClaudeSettings(ctx context.Context) (ClaudeSettings, error) {
	cfg, err := claudeHookConfig(ctx)
	if err != nil {
		return ClaudeSettings{}, err
	}
	data, err := cfg.Read()
	// No settings file means no hooks, which is an answer; anything else means we
	// could not read the answer.
	if errors.Is(err, os.ErrNotExist) {
		return ClaudeSettings{}, nil
	}
	if err != nil {
		logging.Warn(ctx, "claude-code: failed to read settings file", "path", cfg.Path(), "err", err)
		return ClaudeSettings{}, fmt.Errorf("read %s: %w", cfg.Path(), err)
	}

	var settings ClaudeSettings
	if err := json.Unmarshal(data, &settings); err != nil {
		logging.Warn(ctx, "claude-code: failed to parse settings file", "path", cfg.Path(), "err", err)
		return ClaudeSettings{}, fmt.Errorf("parse %s: %w", cfg.Path(), err)
	}
	return settings, nil
}

// AreHooksInstalled checks if Entire hooks are installed.
//
// A missing settings file is an answer — no hooks — while an unreadable or
// malformed one is an error: "we could not tell" and "there are none" are
// different things to a caller deciding whether hooks can be left alone.
func (c *ClaudeCodeAgent) AreHooksInstalled(ctx context.Context) (bool, error) {
	settings, err := loadClaudeSettings(ctx)
	if err != nil {
		return false, err
	}
	// Check for at least one of our hooks (new, wrapped, or legacy format)
	return hasEntireHook(settings.Hooks.Stop), nil
}

// HookConfigState describes how Entire's Claude Code hooks compare to what
// InstallHooks would write today. Aliased to the shared agent-package type so
// `entire status` and `entire doctor` can treat every agent's drift check
// uniformly; the names stay exported here for existing call sites.
//
// For Claude Code, HooksOutdated means Entire hooks are installed but a plain
// install would change them: a required hook is missing (e.g. an older CLI
// wrote them under the now non-firing "Task"/"TodoWrite" matchers), or an
// Entire hook is in a shape this CLI no longer writes or lacks its timeout.
type HookConfigState = agent.HookConfigState

const (
	// HooksAbsent means Entire hooks are not installed in this repo.
	HooksAbsent = agent.HooksAbsent
	// HooksCurrent means the installed hooks match the current config.
	HooksCurrent = agent.HooksCurrent
	// HooksOutdated means the installed hooks are stale.
	// Fix: `entire doctor`, which offers to add missing hooks; otherwise
	// `entire agent add claude-code`, with --force if that does not fix it.
	HooksOutdated = agent.HooksOutdated
)

// CheckHookConfig satisfies agent.HookFreshness by delegating to the
// package-level check, which predates the interface and is still called
// directly by tests.
func (c *ClaudeCodeAgent) CheckHookConfig(ctx context.Context) agent.HookConfigState {
	return CheckHookConfig(ctx)
}

// CheckHookConfig reports whether Entire's Claude Code hooks are absent,
// current, or outdated. It is a read-only diagnostic used by `entire status`
// and `entire doctor`; it never modifies settings. Entire is installed when a
// Stop hook is present. It is outdated when one of the current tool-use
// matchers (Agent, Skill), SubagentStart (for Workflow agents), SubagentStop,
// or StopFailure does not carry its Entire hook, or when HasStaleManagedHooks
// finds an Entire hook an install would prune or give a timeout. Without that
// second check, a hook an older CLI wrote passes as current while a stalled
// `entire` launch can still block Claude Code on it.
func CheckHookConfig(ctx context.Context) HookConfigState {
	settings, err := loadClaudeSettings(ctx)
	// An unreadable or malformed settings file collapses to HooksAbsent
	// deliberately. This is a coarse three-state diagnostic for `entire status`
	// and `entire doctor`, and no caller here acts on "could not tell" —
	// AreHooksInstalled is the API that propagates that distinction to callers
	// which must (e.g. uninstall deciding whether hooks can be left alone).
	// loadClaudeSettings has already logged the failure.
	if err != nil || !hasEntireHook(settings.Hooks.Stop) {
		return HooksAbsent
	}
	if missingRequiredHooks(settings) || (&ClaudeCodeAgent{}).HasStaleManagedHooks(ctx) {
		return HooksOutdated
	}
	return HooksCurrent
}

// MissingRequiredHooks implements agent.RequiredHooksReporter: it reports whether Entire is installed in this repo's
// Claude Code settings but a hook this CLI needs is missing: the half of
// CheckHookConfig that says nothing about commands or timeouts it would
// rewrite. A config a newer CLI wrote still has every hook this one requires,
// so unlike the full check it does not misfire across teammates' CLI versions.
// Read-only; an unreadable file reports false.
//
// That holds only while the required list grows. Removing or renaming a hook
// from missingRequiredHooks would make older CLIs warn about a newer config,
// and their `entire agent add` would rewrite it back.
func (c *ClaudeCodeAgent) MissingRequiredHooks(ctx context.Context) bool {
	settings, err := loadClaudeSettings(ctx)
	return err == nil && hasEntireHook(settings.Hooks.Stop) && missingRequiredHooks(settings)
}

// MissingSessionIntentHook implements agent.RequiredHooksReporter: it reports
// whether Entire is installed in this repo's Claude Code settings without a
// PostToolUse hook that catches the session intent echo, so no intent is sent
// however often the agent echoes one. Read-only; an unreadable file reports
// false.
//
// The shared settings file must lack the hook, so `entire doctor` can add it,
// and so must every project settings file Claude Code loads for this session:
// launched from a subdirectory, the root's shared file is not loaded and
// user-level hooks may catch the echo instead, and the local file can carry
// the hook (see loadedSettingsCatchSessionIntent).
func (c *ClaudeCodeAgent) MissingSessionIntentHook(ctx context.Context, inSession bool) bool {
	settings, err := loadClaudeSettings(ctx)
	if err != nil || !hasEntireHook(settings.Hooks.Stop) || hasSessionIntentHook(settings.Hooks.PostToolUse) {
		return false
	}
	return !loadedSettingsCatchSessionIntent(ctx, inSession)
}

// hasSessionIntentHook reports whether a hook catches the intent echo:
// Entire's session-intent command under a matcher that covers Bash, the
// match-all one installed now or Bash as CLIs up to v0.14.1 installed it,
// with an `if` rule that matches the echo (see hookIfCatchesSessionIntent).
// Claude Code skips a hook whose `if` does not match, so an entry narrowed
// to, say, Bash(git *) catches nothing. Another Entire command under Bash
// does not count: only the session-intent verb parses the echo.
func hasSessionIntentHook(matchers []ClaudeHookMatcher) bool {
	for _, matcher := range matchers {
		if !matcherCoversTool(matcher.Matcher, bashToolName) {
			continue
		}
		for _, hook := range matcher.Hooks {
			if isSessionIntentCommand(hook.Command) && hookIfCatchesSessionIntent(hook.If) {
				return true
			}
		}
	}
	return false
}

// hookIfCatchesSessionIntent reports whether a hook's `if` permission rule
// lets the hook run for the documented intent echo. An empty rule filters
// nothing. A rule for another tool does not match a Bash call. A Bash rule
// with no pattern matches every command; a pattern matches the whole command
// text with * standing for any text, so a pattern with no * matches one exact
// command, and a trailing :* is the older spelling of a trailing " *", space
// included, so Bash(ech:*) no more matches echo than Bash(ech *) does
// (hooks.md, permissions.md).
//
// A rule that is not shaped Tool or Tool(pattern), or an empty Bash() the
// docs do not define, counts as catching the echo: Claude Code may read it in
// a way this check does not, and not knowing must never report the intent
// unsent, the policy matcherCoversTool follows for a matcher Go cannot
// compile.
func hookIfCatchesSessionIntent(rule string) bool {
	if rule == "" {
		return true
	}
	parts := permissionRuleShape.FindStringSubmatch(rule)
	if parts == nil {
		return true
	}
	if parts[1] != bashToolName {
		return false
	}
	pattern := parts[2]
	if pattern == "" {
		return true
	}
	if prefix, ok := strings.CutSuffix(pattern, ":*"); ok {
		pattern = prefix + " *"
	}
	literals := strings.Split(pattern, "*")
	for i, literal := range literals {
		literals[i] = regexp.QuoteMeta(literal)
	}
	return regexp.MustCompile(`(?s)^` + strings.Join(literals, ".*") + `$`).MatchString(sessionIntentEchoSample)
}

// sessionIntentVerb matches the session-intent verb after the agent, and the
// --scope flag user-level commands carry, and before whatever ends it in each
// command shape Entire writes: the end of the command, a space, the sh
// wrapper's closing quote or the Windows wrapper's parenthesis. A longer verb
// that starts with the same words does not match.
var sessionIntentVerb = regexp.MustCompile(`claude-code (?:--scope=[^\s'"]+ )?` + HookNameSessionIntent + `(?:$|[\s'")])`)

// isSessionIntentCommand reports whether command is Entire's session-intent
// hook for Claude Code.
func isSessionIntentCommand(command string) bool {
	return isEntireHook(command) && sessionIntentVerb.MatchString(command)
}

func missingRequiredHooks(settings ClaudeSettings) bool {
	subagentTools := splitMatcherTools(subagentToolMatcher)
	return !hasEntireHookCoveringTools(settings.Hooks.PreToolUse, subagentTools) ||
		!hasEntireHookCoveringTools(settings.Hooks.PostToolUse, subagentTools) ||
		!hasEntireHookCoveringTools(settings.Hooks.PostToolUse, []string{skillToolMatcher}) ||
		!hasSessionIntentHook(settings.Hooks.PostToolUse) ||
		!hasEntireHookCoveringTools(settings.Hooks.SubagentStart, []string{workflowAgentMatcher}) ||
		!hasEntireHook(settings.Hooks.SubagentStop) ||
		!hasEntireHook(settings.Hooks.StopFailure)
}

// dropMisplacedSessionIntentHooks removes session-intent entries that are not
// under the match-all matcher or that carry an if, which limit the hook to some
// tool calls, and prunes matcher groups left empty. Reports whether it removed any.
func dropMisplacedSessionIntentHooks(matchers []ClaudeHookMatcher, command string) ([]ClaudeHookMatcher, bool) {
	result := make([]ClaudeHookMatcher, 0, len(matchers))
	dropped := false
	for _, m := range matchers {
		kept := slices.DeleteFunc(slices.Clone(m.Hooks), func(h ClaudeHookEntry) bool {
			return h.Command == command && (m.Matcher != sessionIntentToolMatcher || h.If != "")
		})
		if len(kept) == len(m.Hooks) {
			result = append(result, m)
			continue
		}
		dropped = true
		if len(kept) > 0 {
			m.Hooks = kept
			result = append(result, m)
		}
	}
	if !dropped {
		return matchers, false
	}
	return result, true
}

// Helper functions for hook management

func hookCommandExists(matchers []ClaudeHookMatcher, command string) bool {
	for _, matcher := range matchers {
		for _, hook := range matcher.Hooks {
			if hook.Command == command {
				return true
			}
		}
	}
	return false
}

func hasEntireHook(matchers []ClaudeHookMatcher) bool {
	for _, matcher := range matchers {
		for _, hook := range matcher.Hooks {
			if isEntireHook(hook.Command) {
				return true
			}
		}
	}
	return false
}

// splitMatcherTools splits a Claude Code tool matcher into its exact tool
// names. Matchers that InstallHooks writes are `|`-separated lists (Claude Code
// also accepts `,`); whitespace around separators is ignored. Returns the tools
// in order, dropping empties.
func splitMatcherTools(matcher string) []string {
	parts := strings.FieldsFunc(matcher, func(r rune) bool { return r == '|' || r == ',' })
	tools := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			tools = append(tools, t)
		}
	}
	return tools
}

// matcherCoversTool reports whether a Claude Code tool matcher runs its hooks
// for tool. An empty or "*" matcher runs for every tool, and a list of tool
// names (letters, digits, underscores and hyphens, separated by | or ,)
// matches its names exactly. Anything else is a JavaScript regular expression;
// it counts when it matches anywhere in the name. One Go cannot compile, such
// as a lookahead, counts as covering the tool: reporting a working hook
// missing would lead doctor to add a second one.
func matcherCoversTool(matcher, tool string) bool {
	if matcher == "" || matcher == "*" {
		return true
	}
	isList := strings.IndexFunc(matcher, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_-|, ", r)
	}) < 0
	if isList {
		return slices.Contains(splitMatcherTools(matcher), tool)
	}
	re, err := regexp.Compile(matcher)
	return err != nil || re.MatchString(tool)
}

// hasEntireHookCoveringTools reports whether an Entire hook is installed under a
// matcher that covers every tool in want, read as matcherCoversTool reads it.
// A widened matcher still counts: "TaskCreate|TaskUpdate|TaskGet" or "*"
// covers {TaskCreate, TaskUpdate}, so users who broaden a matcher aren't
// falsely flagged as outdated. SubagentStart's agent-type matchers follow the
// same rules. The session-intent hook does not count: it runs on every tool
// call but does none of the work these checks look for.
func hasEntireHookCoveringTools(matchers []ClaudeHookMatcher, want []string) bool {
	for _, matcher := range matchers {
		if slices.ContainsFunc(want, func(w string) bool { return !matcherCoversTool(matcher.Matcher, w) }) {
			continue
		}
		for _, hook := range matcher.Hooks {
			if isEntireHook(hook.Command) && !isSessionIntentCommand(hook.Command) {
				return true
			}
		}
	}
	return false
}

func hookCommandExistsWithMatcher(matchers []ClaudeHookMatcher, matcherName, command string) bool {
	for _, matcher := range matchers {
		if matcher.Matcher == matcherName {
			for _, hook := range matcher.Hooks {
				if hook.Command == command {
					return true
				}
			}
		}
	}
	return false
}

// addHookToMatcher appends command with its timeout to the matcher named
// matcherName, creating it if absent.
func addHookToMatcher(matchers []ClaudeHookMatcher, matcherName, command string, timeout int) []ClaudeHookMatcher {
	return addHookEntryToMatcher(matchers, matcherName, ClaudeHookEntry{
		Type:    "command",
		Command: command,
		Timeout: timeout,
	})
}

// addHookEntryToMatcher appends entry to the matcher named matcherName,
// creating it if absent.
func addHookEntryToMatcher(matchers []ClaudeHookMatcher, matcherName string, entry ClaudeHookEntry) []ClaudeHookMatcher {
	// If no matcher name, add to a matcher with empty string
	if matcherName == "" {
		for i, matcher := range matchers {
			if matcher.Matcher == "" {
				matchers[i].Hooks = append(matchers[i].Hooks, entry)
				return matchers
			}
		}
		return append(matchers, ClaudeHookMatcher{
			Matcher: "",
			Hooks:   []ClaudeHookEntry{entry},
		})
	}

	// Find or create matcher with the given name
	for i, matcher := range matchers {
		if matcher.Matcher == matcherName {
			matchers[i].Hooks = append(matchers[i].Hooks, entry)
			return matchers
		}
	}

	return append(matchers, ClaudeHookMatcher{
		Matcher: matcherName,
		Hooks:   []ClaudeHookEntry{entry},
	})
}

// isEntireHook checks if a command is an Entire hook (old or new format)
func isEntireHook(command string) bool {
	return agent.IsManagedHookCommand(command)
}

// dropStaleEntireHooks removes Entire-owned hooks whose command is not one of
// want, per matcher, pruning matchers left with no hooks. want is a set because
// one hook list can hold several Entire commands. See agent.DropStaleManagedHooks for why this runs on
// every install and why the dropped flag matters.
func dropStaleEntireHooks(matchers []ClaudeHookMatcher, want ...string) ([]ClaudeHookMatcher, bool) {
	result := make([]ClaudeHookMatcher, 0, len(matchers))
	dropped := false
	for _, matcher := range matchers {
		kept, d := agent.DropStaleManagedHooks(matcher.Hooks, hookEntryCommand, want)
		if d {
			dropped = true
		}
		if len(kept) > 0 {
			matcher.Hooks = kept
			result = append(result, matcher)
		}
	}
	if !dropped {
		return matchers, false
	}
	return result, true
}

// hookEntryCommand reads the command off a hook entry for the shared helpers.
func hookEntryCommand(e ClaudeHookEntry) string { return e.Command }

// removeEntireHooks removes all Entire hooks from a list of matchers (for simple
// hooks like Stop). It is dropStaleEntireHooks with an empty want set: nothing is
// wanted, so every managed hook is stale.
func removeEntireHooks(matchers []ClaudeHookMatcher) []ClaudeHookMatcher {
	out, _ := dropStaleEntireHooks(matchers)
	return out
}

// removeEntireHooksFromMatchers removes Entire hooks from tool-use matchers (PreToolUse, PostToolUse)
// This handles the nested structure where hooks are grouped by tool matcher (e.g., "Agent", "TaskCreate|TaskUpdate")
func removeEntireHooksFromMatchers(matchers []ClaudeHookMatcher) []ClaudeHookMatcher {
	// Same logic as removeEntireHooks - both work on the same structure
	return removeEntireHooks(matchers)
}

// PermissionConfig implements agent.PermissionConfigOwner so the shared
// retired-deny-rule diagnostics and repair can reach .claude/settings.json
// without knowing Claude Code's layout.
func (c *ClaudeCodeAgent) PermissionConfig(ctx context.Context) (*agent.HookConfigFile, error) {
	return claudeHookConfig(ctx)
}

// HookConfigRelPath implements agent.HookConfigLocator.
func (c *ClaudeCodeAgent) HookConfigRelPath() string { return ".claude/" + ClaudeSettingsFileName }
