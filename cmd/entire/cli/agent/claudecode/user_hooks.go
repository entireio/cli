package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
)

var (
	_ agent.UserHookInstaller   = (*ClaudeCodeAgent)(nil)
	_ agent.EventHookSuperseder = (*ClaudeCodeAgent)(nil)
)

// userHooksVersion is the Entire hook version of the user-level hooks,
// stamped into their --scope value and into Entire's record of its
// user-level files (`user-hooks.json`). Bump it when what the user-level
// install writes changes. Version 1 wrote commands byte-identical to the
// project ones and relied on Claude Code running such a pair once, which
// fails whenever the two differ (an older project install, say).
const userHooksVersion = 2

// UserScopePrefix starts the --scope value of every user-level hook command:
// `entire hooks claude-code --scope=user/v<N> <verb>`, as for Codex. The hooks
// command reads it to step aside for an event the project install handles.
const UserScopePrefix = "user/v"

// userHookCommandPrefix starts every hook command in the user-level settings.
// The flag goes inside the command before it is wrapped, as Codex's does, so
// the wrapper quotes it like any other argument.
func userHookCommandPrefix() string {
	return projectHookCommandPrefix + "--scope=" + UserScopePrefix + strconv.Itoa(userHooksVersion) + " "
}

// userHookCommands builds the user-level hook commands, running binary (see
// agent.UserHookBinary; "" for the first `entire` on PATH).
func userHookCommands(binary string) (hookCommands, error) {
	if binary != "" {
		if err := agent.ValidateHookBinary(binary, false); err != nil {
			return hookCommands{}, fmt.Errorf("cannot pin the entire binary in Claude Code's hooks: %w", err)
		}
	}
	return hookCommands{prefix: userHookCommandPrefix(), binary: binary}, nil
}

// userSettingsFile is the user-level Claude Code settings
// ($CLAUDE_CONFIG_DIR/settings.json, else ~/.claude/settings.json), which
// Claude Code reads in every project. The merge is the one `entire enable`
// uses for the project file, with --scope'd commands, so a hook present in
// both files runs twice and the user-level copy steps aside per event (see
// ProjectHookSupersedesVerb).
func userSettingsFile() (agent.MergedUserFile, error) {
	path, err := userClaudeSettingsPath()
	if err != nil {
		return agent.MergedUserFile{}, err
	}
	return agent.MergedUserFile{
		Path:      path,
		Perm:      0o600,
		Stamp:     userHooksVersion,
		HasEntire: settingsHaveEntireHooks,
		Merge: func(data []byte, exists bool, binary string) ([]byte, int, error) {
			cmds, err := userHookCommands(binary)
			if err != nil {
				return nil, 0, err
			}
			f := &memSettingsFile{path: path, data: data, exists: exists}
			n, err := installHooksIn(f, false, cmds, false)
			if err != nil || f.out == nil {
				return nil, 0, err
			}
			// A write that adds nothing (a stale hook dropped, a timeout set)
			// is still a change.
			return f.out, max(n, 1), nil
		},
		Strip: func(data []byte) ([]byte, bool, error) {
			f := &memSettingsFile{path: path, data: data, exists: true}
			if err := uninstallHooksIn(f, false); err != nil || f.out == nil {
				return nil, false, err
			}
			return f.out, !bytes.Equal(f.out, data), nil
		},
	}, nil
}

// EnsureUserHooks implements agent.UserHookInstaller. A profile whose
// capture moved to the Entire plugin (claude_capture in claude-plugin.json)
// gets no user-level hooks: it returns agent.ErrUserHooksViaPlugin, or
// agent.ErrUserHooksLeftBesidePlugin when Entire's hooks are still in the
// file (a failed removal; they are left as they are, not upgraded), and the
// record is checked again under the lock, so `entire enable --global
// --claude-capture=plugin`, which writes the record before removing the
// hooks, cannot be undone by a command that read the record just before.
func (c *ClaudeCodeAgent) EnsureUserHooks(ctx context.Context, wanted func(context.Context) bool) (agent.UserHookInstall, error) {
	file, err := userSettingsFile()
	if err != nil {
		return agent.UserHookInstall{}, err
	}
	if CapturesThroughPlugin() {
		if state := file.Inspect().State; state == agent.UserHooksCurrent || state == agent.UserHooksOutdated {
			return agent.UserHookInstall{Path: file.Path}, agent.ErrUserHooksLeftBesidePlugin
		}
		return agent.UserHookInstall{Path: file.Path}, agent.ErrUserHooksViaPlugin
	}
	wantedHere := func(ctx context.Context) bool {
		return (wanted == nil || wanted(ctx)) && !CapturesThroughPlugin()
	}
	return file.Ensure(ctx, wantedHere) //nolint:wrapcheck // names the file or its lock
}

// RemoveUserHooks implements agent.UserHookInstaller, for `entire disable
// --global`.
func (c *ClaudeCodeAgent) RemoveUserHooks(ctx context.Context) (bool, string, error) {
	file, err := userSettingsFile()
	if err != nil {
		return false, "", err
	}
	removed, err := file.Remove(ctx)
	return removed, file.Path, err //nolint:wrapcheck // names the file or its lock
}

const (
	preToolUseEvent   = "PreToolUse"
	postToolUseEvent  = "PostToolUse"
	sessionStartEvent = "SessionStart"
)

// hookEventByVerb maps each `entire hooks claude-code` verb to the Claude Code
// hook event Entire installs it under.
var hookEventByVerb = map[string]string{
	HookNameSessionStart:     sessionStartEvent,
	HookNameSessionEnd:       "SessionEnd",
	HookNameStop:             "Stop",
	HookNameStopFailure:      "StopFailure",
	HookNameSubagentStart:    "SubagentStart",
	HookNameSubagentStop:     "SubagentStop",
	HookNameUserPromptSubmit: "UserPromptSubmit",
	HookNamePreTask:          preToolUseEvent,
	HookNamePostTask:         postToolUseEvent,
	HookNamePostTodo:         postToolUseEvent,
	HookNameSessionIntent:    postToolUseEvent,
}

// ProjectHooksSupersede implements agent.UserHookInstaller: the project
// settings take over every event Entire installs (see
// ProjectHookSupersedesVerb). The hooks command asks per event instead, so
// this serves status and doctor, which run outside a Claude session: without
// $CLAUDE_PROJECT_DIR they answer for a session launched in the current
// directory.
func (c *ClaudeCodeAgent) ProjectHooksSupersede(ctx context.Context) bool {
	hooks, ok := projectEntireHookEvents(ctx, true)
	if !ok || !hooks.sessionIntentEveryTool {
		return false
	}
	for event := range EntireHookCommands() {
		if !hooks.events[event] {
			return false
		}
	}
	return true
}

// ProjectHookSupersedesVerb implements agent.EventHookSuperseder: the
// project's .claude/settings.json or .claude/settings.local.json has an Entire
// hook (any command version) for the event verb runs under, so Claude Code
// runs that one and the user-level copy must do nothing. For session-intent the
// project hook must also run on every tool call: one an older CLI limited to
// Bash echo calls leaves the user-level copy to record tool-call activity.
func (c *ClaudeCodeAgent) ProjectHookSupersedesVerb(ctx context.Context, verb string) bool {
	if os.Getenv(ReviewHooksOwnSessionEnvVar) != "" {
		// An `entire review` session carries its own Entire hooks
		// (reviewProfileSettings); they record every event.
		return true
	}
	event, known := hookEventByVerb[verb]
	if !known {
		return false
	}
	hooks, ok := projectEntireHookEvents(ctx, false)
	if verb == HookNameSessionIntent {
		return ok && hooks.sessionIntentEveryTool
	}
	return ok && hooks.events[event]
}

// ReviewHooksOwnSessionEnvVar is set, through the injected settings' env, in
// an `entire review` Claude session whose settings carry Entire's hooks, so
// the user-level copies step aside rather than record each event twice.
const ReviewHooksOwnSessionEnvVar = "ENTIRE_REVIEW_HOOKS_OWN_SESSION"

// projectHooks is what the project Claude settings carry of Entire's hooks.
type projectHooks struct {
	// events holds each hook event with an Entire hook.
	events map[string]bool
	// sessionIntentEveryTool is set when an Entire PostToolUse hook runs on
	// every tool call, as the session-intent hook is installed now.
	sessionIntentEveryTool bool
}

// projectEntireHookEvents reports which hook events the project Claude
// settings that Claude Code actually loads for this session carry an Entire
// hook for. ok is false only when the repository root cannot be resolved.
//
// The two project files have different anchors (see
// https://code.claude.com/docs/en/settings.md):
//   - .claude/settings.json is read from the session's launch directory,
//     which Claude Code exports to hooks as $CLAUDE_PROJECT_DIR. Without it
//     (or outside this worktree) the launch directory is unknown and the
//     shared file contributes nothing: the user-level hooks keep recording
//     rather than step aside for a file Claude Code may not load.
//   - .claude/settings.local.json is read from the repository root, the
//     main checkout's root in a linked worktree; a file older versions left
//     in the launch directory is still read alongside it when that is a
//     subdirectory or a linked worktree's root.
//
// A project file that is the user-level one (a repository at the home
// directory) is skipped, as is one that is absent, unreadable, or malformed:
// it contributes no events, so the user-level hook keeps running rather than
// nobody's.
//
// cwdIsLaunchDir stands the process working directory in for an unset
// $CLAUDE_PROJECT_DIR; only reports outside a session pass it.
func projectEntireHookEvents(ctx context.Context, cwdIsLaunchDir bool) (projectHooks, bool) {
	files, ok := loadedProjectSettings(ctx, cwdIsLaunchDir)
	if !ok {
		return projectHooks{}, false
	}
	hooks := projectHooks{events: map[string]bool{}}
	for _, data := range files {
		var settings struct {
			Hooks map[string]json.RawMessage `json:"hooks"`
		}
		if json.Unmarshal(data, &settings) != nil {
			continue
		}
		for event, raw := range settings.Hooks {
			var matchers []ClaudeHookMatcher
			if json.Unmarshal(raw, &matchers) != nil || !hasEntireHook(matchers) {
				continue
			}
			hooks.events[event] = true
			if event == postToolUseEvent && hasEveryToolSessionIntentHook(matchers) {
				hooks.sessionIntentEveryTool = true
			}
		}
	}
	return hooks, true
}

// hasEveryToolSessionIntentHook reports whether Entire's session-intent hook
// (any command version) in matchers runs on every tool call: under a match-all
// matcher, with no if to narrow it.
func hasEveryToolSessionIntentHook(matchers []ClaudeHookMatcher) bool {
	for _, m := range matchers {
		if m.Matcher != "" && m.Matcher != "*" {
			continue
		}
		for _, h := range m.Hooks {
			if h.If == "" && isSessionIntentCommand(h.Command) {
				return true
			}
		}
	}
	return false
}

// loadedSettingsCatchSessionIntent reports whether a hook catches the session
// intent echo in this session, judged by the project settings Claude Code
// loads (see projectEntireHookEvents): one of them carries Entire's
// session-intent hook, or the user-level hooks carry it. Without a project
// session-intent hook the user-level one runs whatever other project hooks
// there are (see ProjectHookSupersedesVerb), so this answer matches it. An
// unresolved repository or an unknown launch directory answers true: not
// knowing must never report the intent unsent.
//
// inSession is true in the agent's own hooks, which know the launch directory
// only from $CLAUDE_PROJECT_DIR, as the user-level hooks do; a command run by
// hand takes the working directory as the launch directory.
func loadedSettingsCatchSessionIntent(ctx context.Context, inSession bool) bool {
	repoRoot, err := resolveInstallRepoRoot(ctx)
	if err != nil {
		return true
	}
	if _, known := claudeLaunchDirRel(repoRoot, !inSession); !known {
		// The shared file Claude Code loaded is unknown and may carry the hook.
		return true
	}
	files, ok := loadedProjectSettings(ctx, !inSession)
	if !ok {
		return true
	}
	for _, data := range files {
		var settings ClaudeSettings
		if json.Unmarshal(data, &settings) != nil {
			continue
		}
		if hasSessionIntentHook(settings.Hooks.PostToolUse) {
			return true
		}
	}
	return userSettingsCatchSessionIntent()
}

// userSettingsCatchSessionIntent reports whether the user-level Claude Code
// settings carry Entire's session-intent hook. An absent file, or one without
// the hook, answers false; one that cannot be located, read, or parsed
// answers true, so not knowing never reports the intent unsent.
func userSettingsCatchSessionIntent() bool {
	path, err := userClaudeSettingsPath()
	if err != nil {
		return true
	}
	data, err := agent.UserConfigFile{Path: path}.Read()
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	var settings ClaudeSettings
	if json.Unmarshal(data, &settings) != nil {
		return true
	}
	return hasSessionIntentHook(settings.Hooks.PostToolUse)
}

// loadedProjectSettings returns the contents of the project settings files
// Claude Code loads for this session (see projectEntireHookEvents), skipping
// one that is the user-level file or cannot be read. ok is false only when
// the repository root cannot be resolved.
func loadedProjectSettings(ctx context.Context, cwdIsLaunchDir bool) ([][]byte, bool) {
	located, ok := loadedProjectSettingsFiles(ctx, cwdIsLaunchDir)
	if !ok {
		return nil, false
	}
	files := make([][]byte, 0, len(located))
	for _, f := range located {
		files = append(files, f.data)
	}
	return files, true
}

// loadedProjectSettingsFile is one project settings file Claude Code loads,
// with whether it is a personal settings.local.json, which takes precedence
// over the shared file for a key both set.
type loadedProjectSettingsFile struct {
	data  []byte
	local bool
}

// loadedProjectSettingsFiles is loadedProjectSettings with each file's kind.
func loadedProjectSettingsFiles(ctx context.Context, cwdIsLaunchDir bool) ([]loadedProjectSettingsFile, bool) {
	repoRoot, err := resolveInstallRepoRoot(ctx)
	if err != nil {
		return nil, false
	}
	userPath, userErr := userClaudeSettingsPath()
	var files []loadedProjectSettingsFile
	for _, loc := range projectSettingsLocations(ctx, repoRoot, cwdIsLaunchDir) {
		cfg, err := agent.OpenHookConfig(loc.root, loc.rel)
		if err != nil {
			continue
		}
		if userErr == nil && sameExistingFile(cfg.Path(), userPath) {
			continue
		}
		if data, err := cfg.Read(); err == nil {
			files = append(files, loadedProjectSettingsFile{data: data, local: path.Base(loc.rel) == path.Base(claudeLocalSettingsRel)})
		}
	}
	return files, true
}

// projectSettingsLocation is one project settings file, as a root and a path
// relative to it for agent.OpenHookConfig.
type projectSettingsLocation struct{ root, rel string }

// claudeLocalSettingsRel is Claude Code's personal per-project settings file.
const claudeLocalSettingsRel = ".claude/settings.local.json"

// projectSettingsLocations lists the project settings files Claude Code
// loads for this session; see projectEntireHookEvents.
func projectSettingsLocations(ctx context.Context, repoRoot string, cwdIsLaunchDir bool) []projectSettingsLocation {
	mainRoot := claudeMainCheckoutRoot(ctx, repoRoot)
	locs := []projectSettingsLocation{{root: mainRoot, rel: claudeLocalSettingsRel}}
	launchRel, ok := claudeLaunchDirRel(repoRoot, cwdIsLaunchDir)
	if !ok {
		return locs
	}
	locs = append(locs, projectSettingsLocation{root: repoRoot, rel: path.Join(launchRel, ".claude", ClaudeSettingsFileName)})
	if launchRel != "." || !sameExistingFile(mainRoot, repoRoot) {
		// The legacy local file in a launch directory that is not the main
		// checkout's root: a subdirectory or a linked worktree's root. The
		// roots are compared by identity, since git may spell the same
		// checkout two ways through a symlink.
		locs = append(locs, projectSettingsLocation{root: repoRoot, rel: path.Join(launchRel, claudeLocalSettingsRel)})
	}
	return locs
}

// claudeLaunchDirRel returns $CLAUDE_PROJECT_DIR (the session's launch
// directory) relative to repoRoot, slash-separated, or the working directory
// when it is unset and cwdIsLaunchDir. ok is false when neither applies or
// the directory lies outside repoRoot.
func claudeLaunchDirRel(repoRoot string, cwdIsLaunchDir bool) (string, bool) {
	launchDir := os.Getenv("CLAUDE_PROJECT_DIR")
	if launchDir == "" && cwdIsLaunchDir {
		if wd, err := os.Getwd(); err == nil { //nolint:forbidigo // status answers for a session launched here
			launchDir = wd
		}
	}
	if launchDir == "" {
		return "", false
	}
	resolvedLaunch, err := filepath.EvalSymlinks(launchDir)
	if err != nil {
		return "", false
	}
	resolvedRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedLaunch)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// claudeMainCheckoutRoot returns the root Claude Code keeps
// settings.local.json at: the main checkout's root, which differs from
// repoRoot in a linked worktree. Anything else (a bare common directory, an
// unresolvable one) falls back to repoRoot.
func claudeMainCheckoutRoot(ctx context.Context, repoRoot string) string {
	common, err := gitdir.CommonDir(ctx)
	if err != nil || filepath.Base(common) != ".git" {
		return repoRoot
	}
	return filepath.Dir(common)
}

// sameExistingFile reports whether a and b name one existing file or
// directory.
func sameExistingFile(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}

// PromptHookMayFireTwice implements agent.PromptRepeatReporter: it reports
// whether Claude Code can run Entire's UserPromptSubmit hook twice for one
// prompt. Only user-level hooks older than the --scope'd ones can: those
// never step aside and relied on Claude Code running a command present in
// both files once, which holds only when the project's command is
// byte-identical (not an older CLI's unwrapped command or wrapper, say). A
// --scope'd user-level hook steps aside for a project install instead.
// Unreadable files report false.
func (c *ClaudeCodeAgent) PromptHookMayFireTwice(ctx context.Context) bool {
	path, err := userClaudeSettingsPath()
	if err != nil {
		return false
	}
	data, err := agent.UserConfigFile{Path: path}.Read()
	if err != nil {
		return false
	}
	var user ClaudeSettings
	if json.Unmarshal(data, &user) != nil {
		return false
	}
	userCommands := slices.DeleteFunc(entireHookCommands(user.Hooks.UserPromptSubmit), isScopedUserHookCommand)
	if len(userCommands) == 0 {
		return false
	}
	project, err := loadClaudeSettings(ctx)
	if err != nil {
		return false
	}
	for _, command := range entireHookCommands(project.Hooks.UserPromptSubmit) {
		if !slices.Contains(userCommands, command) {
			return true
		}
	}
	return false
}

// isScopedUserHookCommand reports whether command runs a Claude Code hook
// scoped user/v<N>, with the flag written `--scope=` or `--scope ` (quoted or
// not, as claudeCodeHookCalls reads it and the hooks command accepts it), so
// its hook steps aside on its own where the project install runs.
func isScopedUserHookCommand(command string) bool {
	return slices.ContainsFunc(claudeCodeHookCalls(command), func(call claudeCodeHookCall) bool {
		return strings.HasPrefix(call.scope, UserScopePrefix)
	})
}

// entireHookCommands lists the Entire hook commands in matchers.
func entireHookCommands(matchers []ClaudeHookMatcher) []string {
	var commands []string
	for _, matcher := range matchers {
		for _, hook := range matcher.Hooks {
			if isEntireHook(hook.Command) {
				commands = append(commands, hook.Command)
			}
		}
	}
	return commands
}

// InspectUserHooks implements agent.UserHookInstaller. The version is the one
// recorded at install; hooks older than this CLI's are outdated.
func (c *ClaudeCodeAgent) InspectUserHooks(context.Context) agent.UserHookReport {
	file, err := userSettingsFile()
	if err != nil {
		return agent.UserHookReport{State: agent.UserHooksUnavailable, Err: err}
	}
	report := file.Inspect()
	// No stamp (0) is not outdated: only an install writes one, and hooks
	// already current are not reinstalled.
	if report.State == agent.UserHooksCurrent && report.Version > 0 && report.Version < userHooksVersion {
		report.State = agent.UserHooksOutdated
	}
	// Absent on purpose: the plugin captures this profile instead.
	if report.State == agent.UserHooksAbsent && CapturesThroughPlugin() {
		report.State = agent.UserHooksViaPlugin
	}
	return report
}

// settingsHaveEntireHooks reports whether any hook type in a Claude settings
// file runs an Entire command. A hook type whose shape is not Claude's
// matcher list is not Entire's.
func settingsHaveEntireHooks(data []byte) bool {
	var settings struct {
		Hooks map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return true // let the merge or strip report the parse error
	}
	for _, raw := range settings.Hooks {
		var matchers []ClaudeHookMatcher
		if json.Unmarshal(raw, &matchers) == nil && hasEntireHook(matchers) {
			return true
		}
	}
	return false
}

// memSettingsFile runs the shared settings merge on content in memory;
// agent.MergedUserFile does the reading and writing.
type memSettingsFile struct {
	path   string
	data   []byte
	exists bool
	out    []byte
}

func (m *memSettingsFile) Path() string { return m.path }

func (m *memSettingsFile) Read() ([]byte, error) {
	if !m.exists {
		return nil, fs.ErrNotExist
	}
	return m.data, nil
}

func (m *memSettingsFile) Write(data []byte, _ os.FileMode) error {
	m.out = data
	return nil
}

// HookSessionID returns the session_id a hook payload names.
func (*ClaudeCodeAgent) HookSessionID(raw []byte) string {
	return agent.PayloadSessionIDField(raw)
}
