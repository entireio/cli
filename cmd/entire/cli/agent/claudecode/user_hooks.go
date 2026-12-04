package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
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
		Merge: func(data []byte, exists bool) ([]byte, int, error) {
			f := &memSettingsFile{path: path, data: data, exists: exists}
			n, err := installHooksIn(f, false, userHookCommandPrefix())
			if err != nil || f.out == nil {
				return nil, 0, err
			}
			// A write that adds nothing (a stale hook dropped, a timeout set)
			// is still a change.
			return f.out, max(n, 1), nil
		},
		Strip: func(data []byte) ([]byte, bool, error) {
			f := &memSettingsFile{path: path, data: data, exists: true}
			if err := uninstallHooksIn(f); err != nil || f.out == nil {
				return nil, false, err
			}
			return f.out, !bytes.Equal(f.out, data), nil
		},
	}, nil
}

// EnsureUserHooks implements agent.UserHookInstaller.
func (c *ClaudeCodeAgent) EnsureUserHooks(ctx context.Context, wanted func(context.Context) bool) (agent.UserHookInstall, error) {
	file, err := userSettingsFile()
	if err != nil {
		return agent.UserHookInstall{}, err
	}
	return file.Ensure(ctx, wanted) //nolint:wrapcheck // names the file or its lock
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

// hookEventByVerb maps each `entire hooks claude-code` verb to the Claude Code
// hook event Entire installs it under.
var hookEventByVerb = map[string]string{
	HookNameSessionStart:     "SessionStart",
	HookNameSessionEnd:       "SessionEnd",
	HookNameStop:             "Stop",
	HookNameStopFailure:      "StopFailure",
	HookNameSubagentStart:    "SubagentStart",
	HookNameSubagentStop:     "SubagentStop",
	HookNameUserPromptSubmit: "UserPromptSubmit",
	HookNamePreTask:          "PreToolUse",
	HookNamePostTask:         "PostToolUse",
	HookNamePostTodo:         "PostToolUse",
}

// ProjectHooksSupersede implements agent.UserHookInstaller: the project
// settings take over every event Entire installs (see
// ProjectHookSupersedesVerb). The hooks command asks per event instead.
func (c *ClaudeCodeAgent) ProjectHooksSupersede(ctx context.Context) bool {
	hooks, ok := projectEntireHookEvents(ctx)
	if !ok {
		return false
	}
	for event := range EntireHookCommands() {
		if !hooks[event] {
			return false
		}
	}
	return true
}

// ProjectHookSupersedesVerb implements agent.EventHookSuperseder: the
// project's .claude/settings.json or .claude/settings.local.json has an Entire
// hook (any command version) for the event verb runs under, so Claude Code
// runs that one and the user-level copy must do nothing.
func (c *ClaudeCodeAgent) ProjectHookSupersedesVerb(ctx context.Context, verb string) bool {
	event, known := hookEventByVerb[verb]
	if !known {
		return false
	}
	hooks, ok := projectEntireHookEvents(ctx)
	return ok && hooks[event]
}

// projectEntireHookEvents reports which hook events this project's Claude
// settings (shared and local) carry an Entire hook for. ok is false when
// there is no project install to defer to: the project file is the user-level
// one (a repository at the home directory), or neither file could be read.
// A file that is absent contributes nothing; an unreadable or malformed one
// is skipped, so the user-level hook keeps running rather than nobody's.
func projectEntireHookEvents(ctx context.Context) (map[string]bool, bool) {
	repoRoot, err := resolveInstallRepoRoot(ctx)
	if err != nil {
		return nil, false
	}
	userPath, userErr := userClaudeSettingsPath()
	events := map[string]bool{}
	for _, rel := range []string{".claude/" + ClaudeSettingsFileName, ".claude/settings.local.json"} {
		cfg, err := agent.OpenHookConfig(repoRoot, rel)
		if err != nil {
			continue
		}
		if userErr == nil && sameExistingFile(cfg.Path(), userPath) {
			continue
		}
		data, err := cfg.Read()
		if err != nil {
			continue
		}
		var settings struct {
			Hooks map[string]json.RawMessage `json:"hooks"`
		}
		if json.Unmarshal(data, &settings) != nil {
			continue
		}
		for event, raw := range settings.Hooks {
			var matchers []ClaudeHookMatcher
			if json.Unmarshal(raw, &matchers) == nil && hasEntireHook(matchers) {
				events[event] = true
			}
		}
	}
	return events, true
}

// sameExistingFile reports whether a and b name one existing file.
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

// isScopedUserHookCommand reports whether command carries --scope=user/v<N>,
// so its hook steps aside on its own where the project install runs.
func isScopedUserHookCommand(command string) bool {
	return strings.Contains(command, " --scope="+UserScopePrefix)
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
