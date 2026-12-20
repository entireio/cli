package claudecode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	agentpkg "github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

func sessionIntentHookCommand() string {
	return agentpkg.WrapProductionSilentHookCommand("entire hooks claude-code " + HookNameSessionIntent)
}

// A fresh install runs the session-intent hook for every tool call, in the
// background: any call shows the session is still running, and Claude Code
// never waits on the hook.
func TestInstallHooks_SessionIntentHook(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	a := &ClaudeCodeAgent{}
	_, err := a.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	settings := readClaudeSettings(t, tempDir)
	hook, ok := lookupHook(settings.Hooks.PostToolUse, "", sessionIntentHookCommand())
	require.True(t, ok, "session-intent hook not installed under the match-all matcher: %+v", settings.Hooks.PostToolUse)
	require.Empty(t, hook.If, "an if would limit the hook to some tool calls")
	require.NotNil(t, hook.Async)
	require.True(t, *hook.Async)
	require.Zero(t, hook.Timeout, "Claude Code does not enforce a timeout on an async hook")

	before, err := os.ReadFile(filepath.Join(tempDir, ".claude", ClaudeSettingsFileName))
	require.NoError(t, err)
	count, err := a.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Zero(t, count, "a second install must add nothing")
	after, err := os.ReadFile(filepath.Join(tempDir, ".claude", ClaudeSettingsFileName))
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
}

// A user's own Bash hook keeps its if and async values through an install, and
// uninstall removes only Entire's entry.
func TestInstallHooks_SessionIntentHook_KeepsUserBashHook(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	writeSettingsFile(t, tempDir, `{
  "hooks": {
    "PostToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "echo mine", "if": "Bash(git *)", "async": false, "custom": 1}]}
    ]
  }
}`)

	a := &ClaudeCodeAgent{}
	_, err := a.InstallHooks(context.Background(), false)
	require.NoError(t, err)

	settings := readClaudeSettings(t, tempDir)
	mine, ok := lookupHook(settings.Hooks.PostToolUse, "Bash", "echo mine")
	require.True(t, ok)
	require.Equal(t, "Bash(git *)", mine.If)
	assertHookExists(t, settings.Hooks.PostToolUse, "", sessionIntentHookCommand(), "session-intent hook")
	raw, err := os.ReadFile(filepath.Join(tempDir, ".claude", ClaudeSettingsFileName))
	require.NoError(t, err)
	require.Contains(t, string(raw), `"custom": 1`)
	require.Contains(t, string(raw), `"async": false`, "an explicit async false the user wrote survives")

	require.NoError(t, a.UninstallHooks(context.Background()))
	settings = readClaudeSettings(t, tempDir)
	assertNoEntireHookCommand(t, settings.Hooks.PostToolUse, sessionIntentHookCommand())
	_, ok = lookupHook(settings.Hooks.PostToolUse, "Bash", "echo mine")
	require.True(t, ok, "uninstall must keep the user's Bash hook")
}

// An install that cannot read an existing settings file fails rather than
// writing a fresh one over it, which would drop everything else in the file.
// Only a missing file counts as no settings yet.
func TestInstallHooks_UnreadableSettingsFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not honor the permission bits this test removes")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits this test removes")
	}
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	writeSettingsFile(t, tempDir, `{"model": "mine"}`)
	settingsPath := filepath.Join(tempDir, ".claude", ClaudeSettingsFileName)
	require.NoError(t, os.Chmod(settingsPath, 0o200))
	t.Cleanup(func() { require.NoError(t, os.Chmod(settingsPath, 0o600)) })

	_, err := (&ClaudeCodeAgent{}).InstallHooks(context.Background(), false)
	require.Error(t, err)
	require.NoError(t, os.Chmod(settingsPath, 0o600))
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.JSONEq(t, `{"model": "mine"}`, string(data))
}

// A config an older CLI wrote, without the session-intent hook, is outdated so
// `entire status` and `entire doctor` point at the fix.
func TestCheckHookConfig_Outdated_MissingSessionIntentHook(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	a := &ClaudeCodeAgent{}
	_, err := a.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	removePostToolUseMatcher(t, tempDir, sessionIntentToolMatcher)

	require.Equal(t, HooksOutdated, CheckHookConfig(context.Background()))
	_, err = a.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, HooksCurrent, CheckHookConfig(context.Background()))
}

// The banner, the intent request and status ask whether a hook will catch the
// intent echo: Entire's session-intent command under a matcher that covers
// Bash. Another missing hook leaves intent working, another Entire command
// under Bash catches nothing, a working hook under a wider matcher is not
// missing, and a repo where Entire's Claude Code hooks are not installed says
// nothing. The missing-required-hooks check, which the banner's fix pointer
// and doctor's repair use, agrees on the intent hook.
func TestMissingSessionIntentHook(t *testing.T) {
	postTask := ""
	tests := []struct {
		name         string
		install      bool
		edit         func([]ClaudeHookMatcher) []ClaudeHookMatcher
		want         bool
		wantRequired bool
	}{
		{name: "current hooks", install: true},
		{name: "intent hook missing", install: true, edit: dropMatcher(sessionIntentToolMatcher), want: true, wantRequired: true},
		{name: "another hook missing", install: true, edit: dropMatcher("Skill"), wantRequired: true},
		{name: "intent hook under Bash, as older CLIs installed it", install: true, edit: setIntentMatcher("Bash")},
		{name: "another Entire command where the intent hook was", install: true, edit: func(ms []ClaudeHookMatcher) []ClaudeHookMatcher {
			for i := range ms {
				if ms[i].Matcher == sessionIntentToolMatcher {
					for j := range ms[i].Hooks {
						ms[i].Hooks[j].Command = postTask
					}
				}
			}
			return ms
		}, want: true, wantRequired: true},
		{name: "a longer verb that starts with session-intent", install: true, edit: func(ms []ClaudeHookMatcher) []ClaudeHookMatcher {
			for i := range ms {
				if ms[i].Matcher == sessionIntentToolMatcher {
					for j := range ms[i].Hooks {
						ms[i].Hooks[j].Command = strings.Replace(ms[i].Hooks[j].Command, HookNameSessionIntent, HookNameSessionIntent+"-old", 1)
					}
				}
			}
			return ms
		}, want: true, wantRequired: true},
		{name: "intent hook under an anchored pattern", install: true, edit: setIntentMatcher("^Bash$")},
		{name: "intent hook under a pattern for every tool", install: true, edit: setIntentMatcher(".*")},
		{name: "intent hook under a pattern that misses Bash", install: true, edit: setIntentMatcher("Notebook.*"), want: true, wantRequired: true},
		{name: "intent hook under a list without Bash", install: true, edit: setIntentMatcher("Read|Edit"), want: true, wantRequired: true},
		{name: "not installed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir and t.Setenv. Claude Code
			// sets the launch directory for its hooks; clear it so a run
			// inside a Claude session answers for this directory.
			t.Setenv("CLAUDE_PROJECT_DIR", "")
			writeUserSettings(t, userSettingsAbsent)
			tempDir := t.TempDir()
			t.Chdir(tempDir)
			a := &ClaudeCodeAgent{}
			if tt.install {
				_, err := a.InstallHooks(context.Background(), false)
				require.NoError(t, err)
				postTask = postTaskHookCommand(t, tempDir)
			}
			if tt.edit != nil {
				editPostToolUse(t, tempDir, tt.edit)
			}
			ctx := context.Background()
			require.Equal(t, tt.want, a.MissingSessionIntentHook(ctx, false))
			require.Equal(t, tt.wantRequired, a.MissingRequiredHooks(ctx))
		})
	}
}

// Claude Code loads .claude/settings.json from the session's launch directory
// and .claude/settings.local.json from the repository root. With the root's
// shared file lacking the intent hook, intent is still sent when the local
// file carries the hook, or when the session never loads that file and the
// user-level hooks that run instead carry it. Unreadable user-level settings
// count as catching it: not knowing must never report the intent unsent. The
// missing-required-hooks check still reports the shared file, which is what
// teammates load and doctor repairs.
//
// Without $CLAUDE_PROJECT_DIR, a hook in the session does not know which
// shared file Claude Code loaded, so it assumes one catches the echo; status
// and doctor, run by hand, take the working directory as the launch
// directory.
func TestMissingSessionIntentHook_SettingsClaudeLoads(t *testing.T) {
	tests := []struct {
		name      string
		launchDir string // relative to the repo root; "" leaves $CLAUDE_PROJECT_DIR unset
		inSession bool
		local     bool // an intent hook in .claude/settings.local.json
		user      userSettingsState
		want      bool
	}{
		{name: "launched from the root", launchDir: ".", inSession: true, want: true},
		// The project's other PostToolUse hooks do not make the user-level
		// session-intent hook step aside, so it still sends the intent.
		{name: "launched from the root with user-level hooks", launchDir: ".", inSession: true, user: userHooksWithIntent},
		{name: "run by hand from the root with user-level hooks", user: userHooksWithIntent},
		{name: "launched from a subdirectory", launchDir: "sub", inSession: true, user: userHooksWithIntent},
		{name: "launched from a subdirectory without user-level hooks", launchDir: "sub", inSession: true, want: true},
		{name: "launched from a subdirectory with user-level hooks lacking the intent hook", launchDir: "sub", inSession: true, user: userHooksWithoutIntent, want: true},
		{name: "launched from a subdirectory with unreadable user-level settings", launchDir: "sub", inSession: true, user: userSettingsUnreadable},
		{name: "intent hook in the local settings", launchDir: ".", inSession: true, local: true},
		{name: "in a session with no launch directory", inSession: true, user: userHooksWithIntent},
		{name: "in a session with no launch directory or user-level hooks", inSession: true},
		{name: "run by hand from the root", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir and t.Setenv.
			tempDir := t.TempDir()
			t.Chdir(tempDir)
			a := &ClaudeCodeAgent{}
			_, err := a.InstallHooks(context.Background(), false)
			require.NoError(t, err)
			removePostToolUseMatcher(t, tempDir, sessionIntentToolMatcher)
			t.Setenv("CLAUDE_PROJECT_DIR", "")
			if tt.launchDir != "" {
				launchDir := filepath.Join(tempDir, tt.launchDir)
				require.NoError(t, os.MkdirAll(launchDir, 0o750))
				t.Setenv("CLAUDE_PROJECT_DIR", launchDir)
			}
			writeUserSettings(t, tt.user)
			if tt.local {
				writeLocalIntentHook(t, filepath.Join(tempDir, ".claude"))
			}

			ctx := context.Background()
			require.Equal(t, tt.want, a.MissingSessionIntentHook(ctx, tt.inSession))
			require.True(t, a.MissingRequiredHooks(ctx), "the shared file still lacks the hook")
		})
	}
}

// In a linked worktree Claude Code reads settings.local.json at the main
// checkout's root, and still reads a legacy file in the launch directory
// alongside it. A worktree's own local file therefore catches the echo when
// the session was launched at the worktree's root, but not when it was
// launched from a subdirectory. The missing-required-hooks check still
// reports the shared file.
func TestMissingSessionIntentHook_LinkedWorktreeLocalFile(t *testing.T) {
	tests := []struct {
		name      string
		launchDir string // relative to the worktree; "" leaves $CLAUDE_PROJECT_DIR unset
		inSession bool
		inMain    bool // the local file sits at the main checkout's root, not the worktree's
		want      bool
	}{
		{name: "worktree's own local file, launched at its root", launchDir: ".", inSession: true},
		{name: "worktree's own local file, run by hand at its root"},
		{name: "worktree's own local file, launched from a subdirectory", launchDir: "sub", inSession: true, want: true},
		{name: "main checkout's local file, launched at the worktree root", launchDir: ".", inSession: true, inMain: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir and t.Setenv.
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			t.Setenv("CLAUDE_PROJECT_DIR", "")
			main := t.TempDir()
			testutil.InitRepo(t, main)
			testutil.WriteFile(t, main, "f.txt", "x")
			testutil.GitAdd(t, main, "f.txt")
			testutil.GitCommit(t, main, "init")
			wt := filepath.Join(t.TempDir(), "wt")
			testutil.RunGit(t, main, "worktree", "add", "-q", wt)
			t.Chdir(wt)
			a := &ClaudeCodeAgent{}
			_, err := a.InstallHooks(context.Background(), false)
			require.NoError(t, err)
			removePostToolUseMatcher(t, wt, sessionIntentToolMatcher)
			if tt.launchDir != "" {
				launchDir := filepath.Join(wt, tt.launchDir)
				require.NoError(t, os.MkdirAll(launchDir, 0o750))
				t.Setenv("CLAUDE_PROJECT_DIR", launchDir)
			}
			localDir := filepath.Join(wt, ".claude")
			if tt.inMain {
				localDir = filepath.Join(main, ".claude")
			}
			writeLocalIntentHook(t, localDir)

			ctx := context.Background()
			require.Equal(t, tt.want, a.MissingSessionIntentHook(ctx, tt.inSession))
			require.True(t, a.MissingRequiredHooks(ctx), "the shared file still lacks the hook")
		})
	}
}

// writeLocalIntentHook writes a settings.local.json in dir whose only hook is
// Entire's session-intent hook under Bash.
func writeLocalIntentHook(t *testing.T, dir string) {
	t.Helper()
	local := ClaudeSettings{}
	local.Hooks.PostToolUse = []ClaudeHookMatcher{{Matcher: "Bash", Hooks: []ClaudeHookEntry{{Type: "command", Command: sessionIntentHookCommand()}}}}
	data, err := json.Marshal(local)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.local.json"), data, 0o600))
}

// Claude Code skips a hook whose if rule does not match the tool call, so the
// intent hook counts only when its rule matches the documented echo. A Bash
// rule matches the whole command with * for any text, so a rule with no *
// matches one exact command, and a trailing :* is the older spelling of a
// trailing " *", with its space: Bash(ech:*) no more matches echo than
// Bash(ech *) does. A rule Entire cannot parse, or an empty Bash() the docs
// do not define, counts: not knowing must never report the intent unsent.
func TestHasSessionIntentHook_IfCondition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		ifRule string
		want   bool
	}{
		{ifRule: "", want: true},
		{ifRule: "Bash(echo *)", want: true},
		{ifRule: "Bash(echo:*)", want: true},
		{ifRule: "Bash(*)", want: true},
		{ifRule: "Bash(echo*)", want: true},
		{ifRule: "Bash", want: true},
		{ifRule: "Bash()", want: true},
		{ifRule: `Bash(echo "Entire-Session-Intent: goal")`, want: true},
		{ifRule: "Bash(echo *", want: true},
		{ifRule: "not a rule", want: true},
		{ifRule: `Bash(echo "Entire-Session-Intent:*)`},
		{ifRule: "Bash(ech:*)"},
		{ifRule: "Bash(echo:* goal)"},
		{ifRule: "Bash(echo .*)"},
		{ifRule: "Bash(git *)"},
		{ifRule: "Bash(echo)"},
		{ifRule: "Edit(*.ts)"},
	}
	for _, tt := range tests {
		t.Run(tt.ifRule, func(t *testing.T) {
			t.Parallel()
			matchers := []ClaudeHookMatcher{{Matcher: "Bash", Hooks: []ClaudeHookEntry{{Type: "command", Command: sessionIntentHookCommand(), If: tt.ifRule}}}}
			require.Equal(t, tt.want, hasSessionIntentHook(matchers))
		})
	}
}

// An intent hook whose if no longer matches the echo catches nothing, so the
// intent is reported unsent and doctor is pointed at the hooks, whether the
// narrowed entry is in the shared file or in the user-level hooks a session
// launched from a subdirectory runs instead.
func TestMissingSessionIntentHook_NarrowedIf(t *testing.T) {
	tests := []struct {
		name      string
		launchDir string
		user      userSettingsState
		narrow    string // the settings file whose intent entry is narrowed: "shared" or "user"
	}{
		{name: "shared file", launchDir: ".", narrow: "shared"},
		{name: "user-level hooks", launchDir: "sub", user: userHooksWithIntent, narrow: "user"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir and t.Setenv.
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			t.Setenv("CLAUDE_PROJECT_DIR", "")
			tempDir := t.TempDir()
			t.Chdir(tempDir)
			a := &ClaudeCodeAgent{}
			_, err := a.InstallHooks(context.Background(), false)
			require.NoError(t, err)
			launchDir := filepath.Join(tempDir, tt.launchDir)
			require.NoError(t, os.MkdirAll(launchDir, 0o750))
			t.Setenv("CLAUDE_PROJECT_DIR", launchDir)
			writeUserSettings(t, tt.user)
			switch tt.narrow {
			case "shared":
				editPostToolUse(t, tempDir, setSessionIntentIf("Bash(git *)"))
			case "user":
				editPostToolUse(t, tempDir, dropMatcher(sessionIntentToolMatcher))
				editPostToolUseAt(t, filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), ClaudeSettingsFileName), setSessionIntentIf("Bash(git *)"))
			}

			ctx := context.Background()
			require.True(t, a.MissingSessionIntentHook(ctx, true))
			require.True(t, a.MissingRequiredHooks(ctx))
		})
	}
}

// setSessionIntentIf returns an edit that sets the if rule on every Entire
// session-intent entry.
func setSessionIntentIf(rule string) func([]ClaudeHookMatcher) []ClaudeHookMatcher {
	return func(ms []ClaudeHookMatcher) []ClaudeHookMatcher {
		for i := range ms {
			for j := range ms[i].Hooks {
				if isSessionIntentCommand(ms[i].Hooks[j].Command) {
					ms[i].Hooks[j].If = rule
				}
			}
		}
		return ms
	}
}

// userSettingsState is the user-level Claude Code settings a test sets up.
type userSettingsState int

const (
	userSettingsAbsent userSettingsState = iota
	userHooksWithIntent
	userHooksWithoutIntent
	userSettingsUnreadable
)

// writeUserSettings points $CLAUDE_CONFIG_DIR at a fresh directory holding
// the user-level settings state describes.
func writeUserSettings(t *testing.T, state userSettingsState) {
	t.Helper()
	configDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	settingsPath := filepath.Join(configDir, ClaudeSettingsFileName)
	switch state {
	case userSettingsAbsent:
	case userSettingsUnreadable:
		// A directory where the file should be: reading it fails with an
		// error other than not-exist on every platform.
		require.NoError(t, os.Mkdir(settingsPath, 0o750))
	case userHooksWithIntent, userHooksWithoutIntent:
		// The hooks a user-level install writes, with their --scope flag.
		file, err := userSettingsFile()
		require.NoError(t, err)
		data, _, err := file.Merge(nil, false, "")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(settingsPath, data, 0o600))
		if state == userHooksWithoutIntent {
			editPostToolUseAt(t, settingsPath, dropMatcher(sessionIntentToolMatcher))
		}
	}
}

// setIntentMatcher returns an edit that moves the session-intent hook's
// entries, the only ones under the match-all matcher, to matcher.
func setIntentMatcher(matcher string) func([]ClaudeHookMatcher) []ClaudeHookMatcher {
	return setMatcher(sessionIntentToolMatcher, matcher)
}

// setMatcher returns an edit that moves the entries under from to matcher.
func setMatcher(from, matcher string) func([]ClaudeHookMatcher) []ClaudeHookMatcher {
	return func(ms []ClaudeHookMatcher) []ClaudeHookMatcher {
		for i := range ms {
			if ms[i].Matcher == from {
				ms[i].Matcher = matcher
			}
		}
		return ms
	}
}

// Claude Code reads a matcher of letters, digits, underscores, hyphens, | and ,
// as a list of exact tool names, "" and "*" as every tool, and anything else
// as a JavaScript regular expression. A pattern Go cannot compile, such as a
// lookahead, counts as covering the tool: reporting a working hook missing
// would lead doctor to add a second one.
// The intent hook is recognized in every command shape Entire writes, and
// only for the session-intent verb itself.
func TestIsSessionIntentCommand(t *testing.T) {
	t.Parallel()
	verb := "entire hooks claude-code " + HookNameSessionIntent
	tests := []struct {
		name    string
		command string
		want    bool
	}{
		{name: "bare", command: verb, want: true},
		{name: "sh wrapper", command: agentpkg.WrapProductionSilentHookCommand(verb), want: true},
		{name: "windows wrapper", command: agentpkg.WrapProductionSilentHookCommandForOS(verb, true), want: true},
		{name: "user-level scope", command: agentpkg.WrapProductionSilentHookCommand(userHookCommandPrefix() + HookNameSessionIntent), want: true},
		{name: "longer verb", command: agentpkg.WrapProductionSilentHookCommand(verb + "-old")},
		{name: "another verb", command: agentpkg.WrapProductionSilentHookCommand("entire hooks claude-code post-task")},
		{name: "not Entire's", command: "echo claude-code " + HookNameSessionIntent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isSessionIntentCommand(tt.command), tt.command)
		})
	}
}

func TestMatcherCoversTool(t *testing.T) {
	t.Parallel()
	tests := []struct {
		matcher string
		want    bool
	}{
		{matcher: "", want: true},
		{matcher: "*", want: true},
		{matcher: "Bash", want: true},
		{matcher: "Read|Bash", want: true},
		{matcher: "Read, Bash", want: true},
		{matcher: "Bash,my-tool", want: true},
		{matcher: "Bash2"},
		{matcher: "Read|Edit"},
		{matcher: "my-Bash-tool"},
		{matcher: "^Bash$", want: true},
		{matcher: ".*", want: true},
		{matcher: "Ba.h", want: true},
		{matcher: "Notebook.*"},
		{matcher: "^(?!Read$).*", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.matcher, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, matcherCoversTool(tt.matcher, "Bash"))
		})
	}
}

// Every required hook reads its matcher the way Claude Code does, so a working
// Agent or Skill hook under a wider or anchored matcher is not reported
// missing, and doctor does not offer to rewrite a config that already works.
func TestMissingRequiredHooks_MatcherShapes(t *testing.T) {
	tests := []struct {
		name string
		edit func([]ClaudeHookMatcher) []ClaudeHookMatcher
		want bool
	}{
		{name: "Agent hook under every tool", edit: setMatcher(subagentToolMatcher, "*")},
		{name: "Agent hook under an anchored pattern", edit: setMatcher(subagentToolMatcher, "^Agent$")},
		{name: "Skill hook in a hyphenated list", edit: setMatcher(skillToolMatcher, "Skill,my-tool")},
		{name: "Skill hook under a pattern that misses it", edit: setMatcher(skillToolMatcher, "^Read$"), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir and t.Setenv.
			t.Setenv("CLAUDE_PROJECT_DIR", "")
			tempDir := t.TempDir()
			t.Chdir(tempDir)
			a := &ClaudeCodeAgent{}
			_, err := a.InstallHooks(context.Background(), false)
			require.NoError(t, err)
			editPostToolUse(t, tempDir, tt.edit)
			require.Equal(t, tt.want, a.MissingRequiredHooks(context.Background()))
		})
	}
}

// dropMatcher returns an edit that drops every PostToolUse entry under
// matcher, as a config from an older CLI would lack it.
func dropMatcher(matcher string) func([]ClaudeHookMatcher) []ClaudeHookMatcher {
	return func(ms []ClaudeHookMatcher) []ClaudeHookMatcher {
		return slices.DeleteFunc(ms, func(m ClaudeHookMatcher) bool { return m.Matcher == matcher })
	}
}

// postTaskHookCommand returns the post-task command the install wrote, so a
// fixture can put another Entire command where the intent hook was.
func postTaskHookCommand(t *testing.T, tempDir string) string {
	t.Helper()
	settings := readClaudeSettings(t, tempDir)
	for _, m := range settings.Hooks.PostToolUse {
		if m.Matcher == skillToolMatcher {
			require.NotEmpty(t, m.Hooks)
			return m.Hooks[0].Command
		}
	}
	t.Fatal("install wrote no Skill hook")
	return ""
}

// removePostToolUseMatcher drops every PostToolUse entry under matcher from
// the repo's Claude Code settings.
func removePostToolUseMatcher(t *testing.T, tempDir, matcher string) {
	t.Helper()
	editPostToolUse(t, tempDir, dropMatcher(matcher))
}

// editPostToolUse rewrites the PostToolUse entries in the repo's Claude Code
// settings with edit, keeping every other key as it was, and fails if edit
// changed nothing.
func editPostToolUse(t *testing.T, tempDir string, edit func([]ClaudeHookMatcher) []ClaudeHookMatcher) {
	t.Helper()
	editPostToolUseAt(t, filepath.Join(tempDir, ".claude", ClaudeSettingsFileName), edit)
}

// editPostToolUseAt is editPostToolUse for the settings file at settingsPath.
func editPostToolUseAt(t *testing.T, settingsPath string, edit func([]ClaudeHookMatcher) []ClaudeHookMatcher) {
	t.Helper()
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	var settings, hooks map[string]json.RawMessage
	var postToolUse []ClaudeHookMatcher
	require.NoError(t, json.Unmarshal(data, &settings))
	require.NoError(t, json.Unmarshal(settings["hooks"], &hooks))
	require.NoError(t, json.Unmarshal(hooks["PostToolUse"], &postToolUse))
	before := string(hooks["PostToolUse"])
	hooks["PostToolUse"], err = json.Marshal(edit(postToolUse))
	require.NoError(t, err)
	require.NotEqual(t, before, string(hooks["PostToolUse"]), "fixture edit should have changed PostToolUse")
	settings["hooks"], err = json.Marshal(hooks)
	require.NoError(t, err)
	data, err = json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(settingsPath, data, 0o600))
}

// bashEchoSessionIntentConfig is the session-intent entry CLIs up to v0.14.1
// wrote: limited to Bash echo calls. extra is appended to its Bash group.
func bashEchoSessionIntentConfig(extra string) string {
	return fmt.Sprintf(`{
  "hooks": {
    "PostToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": %q, "if": "Bash(echo *)", "async": true}%s]}
    ]
  }
}`, sessionIntentHookCommand(), extra)
}

func countSessionIntentHooks(matchers []ClaudeHookMatcher) int {
	n := 0
	for _, m := range matchers {
		for _, h := range m.Hooks {
			if h.Command == sessionIntentHookCommand() {
				n++
			}
		}
	}
	return n
}

// A config with the Bash echo entry an older CLI wrote is outdated, so
// `entire status` points at the fix, but it is not missing a required hook:
// the session-start banner must not nag about it. Either install moves the
// entry to the match-all matcher and leaves one.
func TestInstallHooks_SessionIntentHook_MigratesBashEcho(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%t", force), func(t *testing.T) {
			tempDir := t.TempDir()
			t.Chdir(tempDir)
			a := &ClaudeCodeAgent{}
			_, err := a.InstallHooks(context.Background(), false)
			require.NoError(t, err)
			settings := readClaudeSettings(t, tempDir)
			settings.Hooks.PostToolUse = slices.DeleteFunc(settings.Hooks.PostToolUse, func(m ClaudeHookMatcher) bool { return m.Matcher == "" })
			async := true
			settings.Hooks.PostToolUse = append(settings.Hooks.PostToolUse, ClaudeHookMatcher{Matcher: "Bash", Hooks: []ClaudeHookEntry{
				{Type: "command", Command: sessionIntentHookCommand(), If: "Bash(echo *)", Async: &async},
			}})
			writeClaudeHooks(t, tempDir, settings.Hooks)

			require.Equal(t, HooksOutdated, CheckHookConfig(context.Background()))
			require.False(t, a.MissingRequiredHooks(context.Background()), "the old entry still satisfies this CLI's banner check")

			_, err = a.InstallHooks(context.Background(), force)
			require.NoError(t, err)
			settings = readClaudeSettings(t, tempDir)
			require.Equal(t, 1, countSessionIntentHooks(settings.Hooks.PostToolUse), "%+v", settings.Hooks.PostToolUse)
			assertHookExists(t, settings.Hooks.PostToolUse, "", sessionIntentHookCommand(), "session-intent hook")
			for _, m := range settings.Hooks.PostToolUse {
				require.NotEqual(t, "Bash", m.Matcher, "the emptied Bash group is pruned")
			}
			require.Equal(t, HooksCurrent, CheckHookConfig(context.Background()))
		})
	}
}

// Moving Entire's entry out of the Bash group keeps a user's hook there as written.
func TestInstallHooks_SessionIntentHook_MigrationKeepsUserBashHook(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	writeSettingsFile(t, tempDir, bashEchoSessionIntentConfig(
		`, {"type": "command", "command": "echo mine", "if": "Bash(git *)", "async": false, "custom": 1}`))

	_, err := (&ClaudeCodeAgent{}).InstallHooks(context.Background(), false)
	require.NoError(t, err)

	settings := readClaudeSettings(t, tempDir)
	require.Equal(t, 1, countSessionIntentHooks(settings.Hooks.PostToolUse))
	assertHookExists(t, settings.Hooks.PostToolUse, "", sessionIntentHookCommand(), "session-intent hook")
	mine, ok := lookupHook(settings.Hooks.PostToolUse, "Bash", "echo mine")
	require.True(t, ok)
	require.Equal(t, "Bash(git *)", mine.If)
	raw, err := os.ReadFile(filepath.Join(tempDir, ".claude", ClaudeSettingsFileName))
	require.NoError(t, err)
	require.Contains(t, string(raw), `"custom": 1`)
	require.Contains(t, string(raw), `"async": false`)
}

// A config holding both the old and the new entry keeps only the new one.
func TestInstallHooks_SessionIntentHook_DropsDuplicateOldEntry(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	a := &ClaudeCodeAgent{}
	_, err := a.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	settings := readClaudeSettings(t, tempDir)
	async := true
	settings.Hooks.PostToolUse = append(settings.Hooks.PostToolUse, ClaudeHookMatcher{Matcher: "Bash", Hooks: []ClaudeHookEntry{
		{Type: "command", Command: sessionIntentHookCommand(), If: "Bash(echo *)", Async: &async},
	}})
	writeClaudeHooks(t, tempDir, settings.Hooks)
	require.Equal(t, HooksOutdated, CheckHookConfig(context.Background()))

	_, err = a.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	settings = readClaudeSettings(t, tempDir)
	require.Equal(t, 1, countSessionIntentHooks(settings.Hooks.PostToolUse))
	assertHookExists(t, settings.Hooks.PostToolUse, "", sessionIntentHookCommand(), "session-intent hook")
}

// Uninstall removes Entire's entry in either shape and keeps a user's
// match-all hook.
func TestUninstallHooks_SessionIntentHook_BothShapes(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	a := &ClaudeCodeAgent{}
	_, err := a.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	settings := readClaudeSettings(t, tempDir)
	async := true
	for i := range settings.Hooks.PostToolUse {
		if settings.Hooks.PostToolUse[i].Matcher == "" {
			settings.Hooks.PostToolUse[i].Hooks = append(settings.Hooks.PostToolUse[i].Hooks, ClaudeHookEntry{Type: "command", Command: "echo mine"})
		}
	}
	settings.Hooks.PostToolUse = append(settings.Hooks.PostToolUse, ClaudeHookMatcher{Matcher: "Bash", Hooks: []ClaudeHookEntry{
		{Type: "command", Command: sessionIntentHookCommand(), If: "Bash(echo *)", Async: &async},
	}})
	writeClaudeHooks(t, tempDir, settings.Hooks)

	require.NoError(t, a.UninstallHooks(context.Background()))
	settings = readClaudeSettings(t, tempDir)
	require.Zero(t, countSessionIntentHooks(settings.Hooks.PostToolUse))
	_, ok := lookupHook(settings.Hooks.PostToolUse, "", "echo mine")
	require.True(t, ok, "uninstall must keep the user's match-all hook")
}

// writeClaudeHooks replaces the hooks in the worktree's Claude settings.
func writeClaudeHooks(t *testing.T, dir string, hooks ClaudeHooks) {
	t.Helper()
	path := filepath.Join(dir, ".claude", ClaudeSettingsFileName)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var settings map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &settings))
	settings["hooks"], err = json.Marshal(hooks)
	require.NoError(t, err)
	data, err = json.Marshal(settings)
	require.NoError(t, err)
	writeSettingsFile(t, dir, string(data))
}

func TestParseHookEvent_SessionIntent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		input      string
		wantIntent string
	}{
		{
			name:       "standalone echo",
			input:      `{"session_id":"s1","tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"echo \"Entire-Session-Intent: ship the intent sender\""}}`,
			wantIntent: "ship the intent sender",
		},
		{
			name:  "subagent echo records no intent",
			input: `{"session_id":"s1","agent_id":"a1","agent_type":"Explore","tool_name":"Bash","tool_input":{"command":"echo \"Entire-Session-Intent: not mine\""}}`,
		},
		{
			name:  "chained echo records no intent",
			input: `{"session_id":"s1","tool_name":"Bash","tool_input":{"command":"echo \"Entire-Session-Intent: x\"; ls"}}`,
		},
		{
			name:  "expansion records no intent",
			input: `{"session_id":"s1","tool_name":"Bash","tool_input":{"command":"echo \"Entire-Session-Intent: $HOME\""}}`,
		},
		{
			name:  "echo without the marker",
			input: `{"session_id":"s1","tool_name":"Bash","tool_input":{"command":"echo hello"}}`,
		},
		{
			name:  "marker in another tool",
			input: `{"session_id":"s1","tool_name":"Write","tool_input":{"command":"echo \"Entire-Session-Intent: x\""}}`,
		},
		{
			name:  "another tool",
			input: `{"session_id":"s1","tool_name":"Read","tool_use_id":"t2","tool_input":{"file_path":"/r/main.go"}}`,
		},
		{
			// An MCP tool's result is a list of content blocks, not an object.
			name:  "MCP tool call",
			input: `{"session_id":"s1","transcript_path":"/t.jsonl","tool_name":"mcp__linear__get_issue","tool_use_id":"t3","tool_input":{"id":"x"},"tool_response":[{"type":"text","text":"done"}]}`,
		},
		{
			name:  "string tool result",
			input: `{"session_id":"s1","tool_name":"WebFetch","tool_input":{"url":"https://example.com"},"tool_response":"page text"}`,
		},
		{
			name:       "echo with a string result",
			input:      `{"session_id":"s1","tool_name":"Bash","tool_input":{"command":"echo \"Entire-Session-Intent: ship it\""},"tool_response":"Entire-Session-Intent: ship it"}`,
			wantIntent: "ship it",
		},
		{
			name:  "subagent tool call",
			input: `{"session_id":"s1","agent_id":"a1","agent_type":"Explore","tool_name":"Grep","tool_input":{"pattern":"x"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			event, err := (&ClaudeCodeAgent{}).ParseHookEvent(context.Background(), HookNameSessionIntent, strings.NewReader(tt.input))
			require.NoError(t, err)
			// Every call shows the session is running; only a standalone echo
			// in the session's own shell also states an intent.
			require.NotNil(t, event)
			require.Equal(t, agentpkg.ToolUse, event.Type)
			require.Equal(t, "s1", event.SessionID)
			require.Equal(t, tt.wantIntent, event.SessionIntent)
			if tt.wantIntent == "" {
				require.Empty(t, event.ToolUseID, "an activity event carries no tool ID")
			}
		})
	}
}

// Every session-intent event keeps the call's transcript path, which is how a
// hook Cursor forwards to Claude Code's settings is told apart.
func TestParseHookEvent_SessionIntent_KeepsTranscriptPath(t *testing.T) {
	t.Parallel()
	for name, input := range map[string]string{
		"activity":    `{"session_id":"s1","transcript_path":"/home/u/.cursor/t.jsonl","tool_name":"Read","tool_input":{}}`,
		"intent echo": `{"session_id":"s1","transcript_path":"/home/u/.cursor/t.jsonl","tool_name":"Bash","tool_input":{"command":"echo \"Entire-Session-Intent: ship it\""}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			event, err := (&ClaudeCodeAgent{}).ParseHookEvent(context.Background(), HookNameSessionIntent, strings.NewReader(input))
			require.NoError(t, err)
			require.NotNil(t, event)
			require.Equal(t, "/home/u/.cursor/t.jsonl", event.SessionRef)
		})
	}
}

// The hook is registered as a subcommand.
func TestHookNames_IncludesSessionIntent(t *testing.T) {
	t.Parallel()
	require.Contains(t, (&ClaudeCodeAgent{}).HookNames(), HookNameSessionIntent)
}
