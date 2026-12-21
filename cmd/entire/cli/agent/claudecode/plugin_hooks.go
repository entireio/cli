package claudecode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

var _ agent.PluginCopySuperseder = (*ClaudeCodeAgent)(nil)

// PluginScopePrefix starts the --scope value of every hook command the
// Entire plugin for Claude Code runs: `entire hooks claude-code
// --scope=user/plugin-v<N> <verb>`. It starts with "user" on purpose: CLIs
// from v0.13.7 on treat any user/ scope as user-level and step aside for a
// project install, so the plugin's hooks are safe next to committed ones even
// on CLIs that predate the plugin scope.
const PluginScopePrefix = "user/plugin-"

// PluginCapabilityToken starts the one line `entire hooks claude-code
// plugin-capabilities` prints. The plugin runs a verb only when this token,
// followed by the verb, is in that line; an older CLI prints help or fails,
// so the plugin stays out of its way.
const PluginCapabilityToken = "entire-claude-plugin-capture v1"

// PluginFreshInstallEnvVar is set to 1 by the plugin's SessionStart script
// when it installed the CLI during this SessionStart: the project's committed
// SessionStart hook started alongside it and looked `entire` up before the
// install finished, so it does not count as handling the event (see
// projectCopyCanRun for why that is a race, not a guarantee).
const PluginFreshInstallEnvVar = "ENTIRE_PLUGIN_FRESH_INSTALL"

// PluginSessionContextFileEnvVar names a file holding the plugin
// SessionStart script's own model context. The CLI's plugin-scope
// session-start output carries it, so the hook emits one JSON object.
const PluginSessionContextFileEnvVar = "ENTIRE_PLUGIN_SESSION_CONTEXT_FILE"

// PluginRootEnvVar is where Claude Code tells a plugin hook the plugin's own
// installed directory; RecordPluginRun reads the plugin version from the
// manifest there.
const PluginRootEnvVar = "CLAUDE_PLUGIN_ROOT"

// PluginID is the Entire plugin's id in Claude Code's enabledPlugins.
const PluginID = "entire@entire"

// pluginCaptureVerbs are the verbs the Entire plugin may run in plugin scope.
// post-todo is retired and never run by the plugin.
var pluginCaptureVerbs = []string{
	HookNameSessionStart,
	HookNameSessionEnd,
	HookNameStop,
	HookNameStopFailure,
	HookNameSubagentStart,
	HookNameSubagentStop,
	HookNameUserPromptSubmit,
	HookNamePreTask,
	HookNamePostTask,
	HookNameSessionIntent,
}

// PluginCaptureVerbs returns the verbs the Entire plugin may run, in the
// order `plugin-capabilities` lists them.
func PluginCaptureVerbs() []string {
	return slices.Clone(pluginCaptureVerbs)
}

// PluginCapabilitiesLine is the line `entire hooks claude-code
// plugin-capabilities` prints, without the newline.
func PluginCapabilitiesLine() string {
	return PluginCapabilityToken + " " + strings.Join(pluginCaptureVerbs, " ")
}

// HookSpec is one hook Entire installs in a project's .claude/settings.json:
// the event, its matcher, the verb the command runs, the timeout in seconds
// (0 for Claude Code's default), its `if` (no hook carries one now; CLIs up to
// v0.14.1 gave the session-intent hook one), and whether it runs async.
type HookSpec struct {
	Event   string
	Matcher string
	Verb    string
	Timeout int
	If      string
	Async   bool
}

// CommittedHookSpecs lists every hook `entire enable` installs for Claude
// Code, so the plugin's hooks.json can be checked against it.
func CommittedHookSpecs() []HookSpec {
	// Every simple hook is alone in its event, so the event names its verb.
	verbByEvent := make(map[string]string, len(hookEventByVerb))
	for verb, event := range hookEventByVerb {
		if event != postToolUseEvent {
			verbByEvent[event] = verb
		}
	}
	simple := entireSimpleHooks(projectHookCommands)
	specs := make([]HookSpec, 0, len(simple)+4)
	for _, h := range simple {
		specs = append(specs, HookSpec{Event: h.hookType, Matcher: h.matcher, Verb: verbByEvent[h.hookType], Timeout: h.timeout})
	}
	return append(specs,
		HookSpec{Event: preToolUseEvent, Matcher: subagentToolMatcher, Verb: HookNamePreTask, Timeout: captureHookTimeoutSec},
		HookSpec{Event: postToolUseEvent, Matcher: subagentToolMatcher, Verb: HookNamePostTask, Timeout: checkpointHookTimeoutSec},
		HookSpec{Event: postToolUseEvent, Matcher: skillToolMatcher, Verb: HookNamePostTask, Timeout: checkpointHookTimeoutSec},
		HookSpec{Event: postToolUseEvent, Matcher: sessionIntentToolMatcher, Verb: HookNameSessionIntent, Async: true},
	)
}

// PluginCopySuperseded implements agent.PluginCopySuperseder. The plugin copy
// of a hook does nothing when, in this order:
//  1. this is an `entire review` session, which carries its own hooks;
//  2. Claude Code capture is not opted in for this repository: no project
//     Entire hook, no project enabledPlugins entry turning the plugin on, and
//     no user-tier rule (global enable, a folder or org rule) covering it; a
//     project enabledPlugins entry turning the plugin off opts out;
//  3. the project copy will act: a loaded project settings file has a hook
//     running `entire hooks claude-code <verb>` for this event (settingsHooks.cover)
//     and that command will run (projectCopyCanRun);
//  4. the user-level copy will act: the user settings carry Entire's hook for
//     this verb and matcher, the copy does not step aside for a project hook
//     on the same event (for session-intent, one that runs on every tool
//     call), and its binary is there.
//
// Otherwise the plugin captures. A malformed settings file covers nothing.
func (c *ClaudeCodeAgent) PluginCopySuperseded(ctx context.Context, verb string, payload []byte) bool {
	if os.Getenv(ReviewHooksOwnSessionEnvVar) != "" {
		return true
	}
	event, known := hookEventByVerb[verb]
	if !known {
		return true
	}
	project := loadPluginProjectView(ctx)
	if !pluginCaptureOptedIn(ctx, project) {
		return true
	}
	want := pluginHookTarget{verb: verb, event: event, matchOn: payloadMatchTarget(verb, payload)}
	if projectCopyCanRun(verb, project.hooks.cover(want)) {
		return true
	}
	return userCopyWillAct(want, project)
}

// pluginHookTarget is the hook a plugin event stands for: the verb, its
// event, and the tool name or agent type the event's matchers filter on (""
// for events without one, or a payload that names none).
type pluginHookTarget struct {
	verb, event, matchOn string
}

// payloadMatchTarget returns the field verb's matchers filter on: the tool
// name for the tool hooks, the agent type for SubagentStart and SubagentStop,
// and the source (startup, resume, clear, compact) for SessionStart. Claude
// Code ignores the matcher of every other event Entire hooks.
func payloadMatchTarget(verb string, payload []byte) string {
	var fields struct {
		ToolName  string `json:"tool_name"`
		AgentType string `json:"agent_type"`
		Source    string `json:"source"`
	}
	if json.Unmarshal(payload, &fields) != nil {
		return ""
	}
	switch verb {
	case HookNamePreTask, HookNamePostTask, HookNameSessionIntent, HookNamePostTodo:
		return fields.ToolName
	case HookNameSubagentStart, HookNameSubagentStop:
		return fields.AgentType
	case HookNameSessionStart:
		return fields.Source
	default:
		return ""
	}
}

// settingsHooks is the hooks of one or more settings files, by event. A hook
// type that does not parse as Claude's matcher list contributes nothing.
type settingsHooks map[string][]ClaudeHookMatcher

func (h settingsHooks) add(data []byte) {
	var file struct {
		Hooks map[string]json.RawMessage `json:"hooks"`
	}
	if json.Unmarshal(data, &file) != nil {
		return
	}
	for event, raw := range file.Hooks {
		var matchers []ClaudeHookMatcher
		if json.Unmarshal(raw, &matchers) == nil {
			h[event] = append(h[event], matchers...)
		}
	}
}

// anyEntire reports whether any event carries an Entire hook.
func (h settingsHooks) anyEntire() bool {
	for _, matchers := range h {
		if hasEntireHook(matchers) {
			return true
		}
	}
	return false
}

// cover returns the hook commands under want's event that run want.verb for
// want: the entry's matcher covers want.matchOn (matcherCoversForDedupe), its
// `if` is empty or the plugin's own for the verb (pluginHookIf), and its
// command invokes `entire hooks claude-code <want.verb>` (claudeCodeHookVerbs).
// nil when none does.
//
// This is exact for every hook shape and filter `entire enable` and global
// enable write, and errs toward the plugin capturing for anything it cannot
// evaluate. What it does not model: a command that names the invocation
// without running it (an echo of it, say) still covers, and a wrapper that
// hides the invocation (a script that runs entire) does not.
func (h settingsHooks) cover(want pluginHookTarget) []string {
	var commands []string
	for _, matcher := range h[want.event] {
		if want.matchOn != "" && !matcherCoversForDedupe(matcher.Matcher, want.matchOn) {
			continue
		}
		for _, hook := range matcher.Hooks {
			if hookRunsVerb(hook, want.verb) {
				commands = append(commands, hook.Command)
			}
		}
	}
	return commands
}

// hookRunsVerb reports whether a hook entry runs `entire hooks claude-code
// <verb>` on every event the plugin's own hook for verb runs on: an `if`
// other than the plugin's narrows it to fewer tool calls, or different ones.
func hookRunsVerb(hook ClaudeHookEntry, verb string) bool {
	if hook.If != "" && hook.If != pluginHookIf(verb) {
		return false
	}
	return slices.Contains(claudeCodeHookVerbs(hook.Command), verb)
}

// pluginHookIf is the `if` the plugin's hook for verb carries, which is the
// one `entire enable` installs (CommittedHookSpecs); "" for none.
func pluginHookIf(verb string) string {
	for _, spec := range CommittedHookSpecs() {
		if spec.Verb == verb && spec.If != "" {
			return spec.If
		}
	}
	return ""
}

// matcherCoversForDedupe is matcherCoversTool for the step-aside decision,
// with the opposite bias for a matcher Go cannot compile (a lookahead, say):
// it covers nothing, so the plugin captures rather than trusting a hook
// that may never fire. "*" is the one non-regexp form matcherCoversTool
// reads, and it covers everything.
func matcherCoversForDedupe(matcher, target string) bool {
	if !matcherCoversTool(matcher, target) {
		return false
	}
	if matcher == "*" {
		return true
	}
	_, err := regexp.Compile(matcher)
	return err == nil
}

// claudeCodeHookInvocation matches `entire hooks claude-code [--scope=<s>]
// <verb>` anywhere in a hook command, with the scope and the verb as its
// groups: after environment assignments, `exec`, or a wrapper Entire writes
// or not; for a bare `entire`, a pinned path (quoted or not, `entire.exe` on
// Windows), or a local-dev launcher older versions wrote
// (`scripts/entire-dev`, `cmd/entire/main.go`). The verb ends at the end of
// the command, a space, a quote, a closing parenthesis, or a shell operator,
// so a longer verb that starts with the same words does not match a shorter
// one.
var claudeCodeHookInvocation = regexp.MustCompile(`(?:^|[\s'"/\\;&|(])(?i:entire)(?:-dev|/main\.go|(?i:\.exe))?['"]?` + claudeCodeHookTail)

// managedClaudeCodeHookInvocation is claudeCodeHookInvocation for a command
// agent.IsManagedHookCommand recognizes, where the program is whatever
// binary global enable pinned: any word, since a pin keeps the binary's own
// name (`entire-beta`, a release asset's name).
var managedClaudeCodeHookInvocation = regexp.MustCompile(`\S` + claudeCodeHookTail)

// claudeCodeHookTail is the part of a Claude Code hook invocation after the
// program: the subcommand, an optional --scope (`=` or a space), and the verb.
const claudeCodeHookTail = `\s+hooks\s+claude-code\s+(?:--scope(?:=|\s+)['"]?([^\s'"]+)['"]?\s+)?([a-z][a-z0-9-]*)(?:$|[\s'");&|<>])`

// claudeCodeHookCall is one `entire hooks claude-code` invocation in a hook
// command: its --scope value ("" for none) and its verb.
type claudeCodeHookCall struct {
	scope, verb string
}

// claudeCodeHookCalls returns the Claude Code hook invocations command makes,
// in order; nil when it makes none. Unlike agent.IsManagedHookCommand, which
// decides what Entire may rewrite or delete, it also reads commands Entire
// did not write, such as one prefixed with an environment assignment, since
// those run the verb all the same.
func claudeCodeHookCalls(command string) []claudeCodeHookCall {
	re := claudeCodeHookInvocation
	if agent.IsManagedHookCommand(command) {
		re = managedClaudeCodeHookInvocation
	}
	var calls []claudeCodeHookCall
	for _, m := range re.FindAllStringSubmatch(command, -1) {
		calls = append(calls, claudeCodeHookCall{scope: m[1], verb: m[2]})
	}
	return calls
}

// claudeCodeHookVerbs returns the verbs of claudeCodeHookCalls, in order.
func claudeCodeHookVerbs(command string) []string {
	var verbs []string
	for _, call := range claudeCodeHookCalls(command) {
		verbs = append(verbs, call.verb)
	}
	return verbs
}

// pluginProjectView is what the project settings Claude Code loads for this
// session say about Entire: their hooks, and the enabledPlugins entry for the
// Entire plugin (nil when neither file sets it).
type pluginProjectView struct {
	hooks         settingsHooks
	pluginEnabled *bool
}

// loadPluginProjectView reads the project settings Claude Code loads for this
// session (see projectEntireHookEvents). The personal settings.local.json
// takes precedence over the shared file for enabledPlugins.
func loadPluginProjectView(ctx context.Context) pluginProjectView {
	view := pluginProjectView{hooks: settingsHooks{}}
	files, _ := loadedProjectSettingsFiles(ctx, false) // unresolved repository: no project files
	var shared, local *bool
	for _, f := range files {
		view.hooks.add(f.data)
		enabled := enabledPluginEntry(f.data)
		switch {
		case enabled == nil:
		case f.local:
			local = enabled
		default:
			shared = enabled
		}
	}
	view.pluginEnabled = shared
	if local != nil {
		view.pluginEnabled = local
	}
	return view
}

// enabledPluginEntry returns the boolean a settings file sets for the Entire
// plugin under enabledPlugins, or nil when it sets none (or not a boolean).
func enabledPluginEntry(data []byte) *bool {
	var file struct {
		EnabledPlugins map[string]json.RawMessage `json:"enabledPlugins"`
	}
	if json.Unmarshal(data, &file) != nil {
		return nil
	}
	raw, ok := file.EnabledPlugins[PluginID]
	if !ok {
		return nil
	}
	var enabled bool
	if json.Unmarshal(raw, &enabled) != nil {
		return nil
	}
	return &enabled
}

// PluginEnabledForUser reports whether the current profile's user-level
// settings (settings.json in the resolved Claude config directory) turn the
// Entire plugin on under enabledPlugins, as `claude plugin install` does at
// its default user scope: the plugin then loads in every project that does
// not turn it off. A plugin turned on only in some project's settings loads
// only there, so it cannot take over capture from the user-level hooks.
// Unreadable or malformed settings read as off.
func PluginEnabledForUser() bool {
	path, err := userClaudeSettingsPath()
	if err != nil {
		return false
	}
	data, err := agent.UserConfigFile{Path: path}.Read()
	if err != nil {
		return false
	}
	enabled := enabledPluginEntry(data)
	return enabled != nil && *enabled
}

// pluginCaptureOptedIn reports whether Claude Code capture is wanted in this
// repository: see PluginCopySuperseded.
func pluginCaptureOptedIn(ctx context.Context, project pluginProjectView) bool {
	if project.pluginEnabled != nil && !*project.pluginEnabled {
		return false
	}
	if project.hooks.anyEntire() || project.pluginEnabled != nil {
		return true
	}
	root, err := paths.WorktreeRoot(ctx)
	return err == nil && settings.UserTierConfiguresRepo(ctx, root)
}

// projectCopyCanRun reports whether any of the project's Entire commands
// covering the event will run (agent.HookBinaryRuns): the production form
// looks `entire` up on the PATH the plugin's hook was given, which is the
// PATH Claude Code gives every hook; a pinned form needs its binary; a bare
// local-dev form runs from the working tree; any other command, one Entire
// did not write included, is read as needing `entire` on PATH.
//
// The project SessionStart hook of a session whose plugin installed the CLI
// during that SessionStart is read as not running. Claude Code starts every
// hook matching an event in parallel, with no order between them, so this is
// a race the project hook is all but certain to lose, not a guarantee: the
// plugin sets ENTIRE_PLUGIN_FRESH_INSTALL only when it found no CLI at all,
// then downloads and checksums a release before the binary exists, while the
// project wrapper looks `entire` up within milliseconds of starting. If the
// project hook were delayed past the install, and the install went to a
// directory on its PATH (/usr/local/bin can be), both copies would handle
// that SessionStart. That is a duplicate, not a loss: session-start is
// idempotent (the banner is claimed once, the agent hint is first-writer, and
// the phase transition is a no-op from IDLE). Nothing here can observe which
// way the race went.
func projectCopyCanRun(verb string, commands []string) bool {
	if len(commands) == 0 {
		return false
	}
	if verb == HookNameSessionStart && os.Getenv(PluginFreshInstallEnvVar) == "1" {
		return false
	}
	return slices.ContainsFunc(commands, projectCommandActs)
}

// projectCommandActs reports whether a project hook command covering the
// event will act. One carrying a user scope (`--scope=user/…` or
// `--scope user/…`, which includes the plugin's own scope) does not count: a
// user/v<N> command steps aside wherever a project file has an Entire hook
// for the event, which it is itself, and a plugin-scope one would only run
// this decision again, so counting it would make both copies decline.
func projectCommandActs(command string) bool {
	for _, call := range claudeCodeHookCalls(command) {
		if strings.HasPrefix(call.scope, "user/") {
			return false
		}
	}
	return agent.HookBinaryRuns(command)
}

// userCopyWillAct reports whether the user-level settings' Entire hook will
// handle want: one covers it, does not step aside for the project (a --scope'd
// user hook steps aside as ProjectHookSupersedesVerb decides, see
// projectSupersedesUserCopy; an older unscoped one never does), and its
// binary is there.
func userCopyWillAct(want pluginHookTarget, project pluginProjectView) bool {
	path, err := userClaudeSettingsPath()
	if err != nil {
		return false
	}
	data, err := agent.UserConfigFile{Path: path}.Read()
	if err != nil {
		return false // absent or unreadable: no user copy runs from it
	}
	user := settingsHooks{}
	user.add(data)
	projectSupersedes := projectSupersedesUserCopy(want, project)
	for _, command := range user.cover(want) {
		if projectSupersedes && isScopedUserHookCommand(command) {
			continue
		}
		if agent.HookBinaryRuns(command) {
			return true
		}
	}
	return false
}

// projectSupersedesUserCopy is ProjectHookSupersedesVerb read from the
// project view: a project file has an Entire hook for want's event, and for
// session-intent that hook runs on every tool call. One an older CLI limited
// to Bash echo calls leaves the user-level copy running, so the plugin copy
// must not count on it stepping aside.
func projectSupersedesUserCopy(want pluginHookTarget, project pluginProjectView) bool {
	matchers := project.hooks[want.event]
	if want.verb == HookNameSessionIntent {
		return hasEveryToolSessionIntentHook(matchers)
	}
	return hasEntireHook(matchers)
}

// pluginSessionContextMaxBytes bounds the plugin's SessionStart context.
const pluginSessionContextMaxBytes = 64 << 10

// readPluginSessionContext returns the plugin SessionStart script's own
// model context from the file $ENTIRE_PLUGIN_SESSION_CONTEXT_FILE names, at
// most pluginSessionContextMaxBytes of it; "" when unset or unreadable.
func readPluginSessionContext() string {
	name := os.Getenv(PluginSessionContextFileEnvVar)
	if name == "" || !filepath.IsAbs(name) {
		return ""
	}
	f, err := os.Open(name) //nolint:gosec // the plugin's own SessionStart script wrote this file and named it
	if err != nil {
		return ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, pluginSessionContextMaxBytes))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

var _ agent.SessionStartContextWriter = (*ClaudeCodeAgent)(nil)

// PluginSessionContext implements agent.SessionStartContextWriter: the
// context the plugin's SessionStart script wrote for its plugin-scope hook.
func (c *ClaudeCodeAgent) PluginSessionContext() string {
	return readPluginSessionContext()
}

// WriteSessionStartResponse implements agent.SessionStartContextWriter: it
// writes a SessionStart hook response that shows message to the user and
// adds additionalContext to the model context, as one JSON object: Claude
// Code reads one per hook.
func (c *ClaudeCodeAgent) WriteSessionStartResponse(message, additionalContext string) error {
	return writeSessionStartResponse(os.Stdout, message, additionalContext)
}

func writeSessionStartResponse(w io.Writer, message, additionalContext string) error {
	type hookSpecificOutput struct {
		HookEventName     string `json:"hookEventName"`
		AdditionalContext string `json:"additionalContext"`
	}
	resp := struct {
		SystemMessage      string              `json:"systemMessage,omitempty"`
		HookSpecificOutput *hookSpecificOutput `json:"hookSpecificOutput,omitempty"`
	}{SystemMessage: message}
	if additionalContext != "" {
		resp.HookSpecificOutput = &hookSpecificOutput{HookEventName: sessionStartEvent, AdditionalContext: additionalContext}
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(resp); err != nil {
		return fmt.Errorf("failed to encode hook response: %w", err)
	}
	return nil
}
