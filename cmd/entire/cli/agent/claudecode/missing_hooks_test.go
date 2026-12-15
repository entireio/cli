package claudecode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	agentpkg "github.com/entireio/cli/cmd/entire/cli/agent"

	"github.com/stretchr/testify/require"
)

// editClaudeHooks rewrites the hooks block of .claude/settings.json in dir
// through edit, as a hand edit or a newer CLI would.
func editClaudeHooks(t *testing.T, dir string, edit func(hooks map[string]any)) {
	t.Helper()
	path := filepath.Join(dir, ".claude", "settings.json")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var settings map[string]any
	require.NoError(t, json.Unmarshal(data, &settings))
	hooks, ok := settings["hooks"].(map[string]any)
	require.True(t, ok, "settings have no hooks block")
	edit(hooks)
	data, err = json.MarshalIndent(settings, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// withoutIntentMatcher returns the PostToolUse list without the Bash entry,
// as a user who dislikes the session-intent hook deletes it by hand.
func withoutIntentMatcher(t *testing.T, list any) []any {
	t.Helper()
	matcher := sessionIntentToolMatcher
	entries, ok := list.([]any)
	require.True(t, ok, "hook list is not an array")
	kept := make([]any, 0, len(entries))
	found := false
	for _, entry := range entries {
		m, ok := entry.(map[string]any)
		require.True(t, ok, "hook list entry is not an object")
		if m["matcher"] == matcher {
			found = true
			continue
		}
		kept = append(kept, entry)
	}
	require.True(t, found, "no %q matcher to remove", matcher)
	return kept
}

// A config a newer CLI wrote carries Entire hooks this CLI does not know. With
// the Bash entry deleted by hand, the add-only install puts the session-intent
// hook back and leaves every other entry, Entire's newer ones and the user's
// own, exactly as written. The full install would drop the newer ones as stale.
func TestInstallMissingHooks_KeepsNewerEntireHooks(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	ctx := context.Background()
	c := &ClaudeCodeAgent{}
	_, err := c.InstallHooks(ctx, false)
	require.NoError(t, err)

	newerPostToolUse := agentpkg.WrapProductionSilentHookCommand("entire hooks claude-code new-thing")
	newerStop := agentpkg.WrapProductionSilentHookCommand("entire hooks claude-code stop --newer-flag")
	editClaudeHooks(t, tempDir, func(hooks map[string]any) {
		post := withoutIntentMatcher(t, hooks["PostToolUse"])
		hooks["PostToolUse"] = append(post, map[string]any{
			"matcher": "Edit",
			"hooks":   []any{map[string]any{"type": "command", "command": newerPostToolUse, "timeout": 5}},
		})
		stop, ok := hooks["Stop"].([]any)
		require.True(t, ok, "Stop is not a hook list")
		hooks["Stop"] = append(stop, map[string]any{
			"matcher": "",
			"hooks": []any{
				map[string]any{"type": "command", "command": newerStop, "timeout": 30},
				map[string]any{"type": "command", "command": "echo mine"},
			},
		})
	})
	require.True(t, c.MissingRequiredHooks(ctx), "the deleted Bash entry must read as missing")

	added, err := c.InstallMissingHooks(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, added, "only the session-intent hook was missing")
	require.False(t, c.MissingRequiredHooks(ctx))

	settings := readClaudeSettings(t, tempDir)
	intent, ok := lookupHook(settings.Hooks.PostToolUse, sessionIntentToolMatcher, entireSessionIntentHookCommand(projectHookCommands))
	require.True(t, ok, "session-intent hook was not added")
	require.Empty(t, intent.If, "the hook runs on every tool call, with no if")
	require.NotNil(t, intent.Async)
	require.True(t, *intent.Async)

	newer, ok := lookupHook(settings.Hooks.PostToolUse, "Edit", newerPostToolUse)
	require.True(t, ok, "the newer PostToolUse hook was dropped")
	require.Equal(t, 5, newer.Timeout)
	stop, ok := lookupHook(settings.Hooks.Stop, "", newerStop)
	require.True(t, ok, "the newer Stop hook was dropped")
	require.Equal(t, 30, stop.Timeout)
	assertHookExists(t, settings.Hooks.Stop, "", "echo mine", "the user's own Stop hook")
	// This CLI cannot tell the newer Stop shape from a stale one, so the
	// config still reads as outdated, as any newer config does; doctor's
	// drift check reports that and names `entire agent add`, which is the
	// user's call, not this repair's.
	require.Equal(t, HooksOutdated, CheckHookConfig(ctx))
}

// A matcher the user widened, such as "Agent|Foo", still covers the tool, so
// the hook under it is present and no second copy is added under "Agent".
func TestInstallMissingHooks_WidenedMatcherCounts(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	ctx := context.Background()
	c := &ClaudeCodeAgent{}
	_, err := c.InstallHooks(ctx, false)
	require.NoError(t, err)
	editClaudeHooks(t, tempDir, func(hooks map[string]any) {
		hooks["PostToolUse"] = withoutIntentMatcher(t, hooks["PostToolUse"])
		pre, ok := hooks["PreToolUse"].([]any)
		require.True(t, ok, "PreToolUse is not a hook list")
		first, ok := pre[0].(map[string]any)
		require.True(t, ok, "PreToolUse entry is not an object")
		require.Equal(t, subagentToolMatcher, first["matcher"])
		first["matcher"] = subagentToolMatcher + "|Foo"
	})

	added, err := c.InstallMissingHooks(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, added)

	settings := readClaudeSettings(t, tempDir)
	preTask, _ := entireToolUseHookCommands(projectHookCommands)
	assertHookExists(t, settings.Hooks.PreToolUse, subagentToolMatcher+"|Foo", preTask, "pre-task under the widened matcher")
	_, ok := lookupHook(settings.Hooks.PreToolUse, subagentToolMatcher, preTask)
	require.False(t, ok, "pre-task doubled under the exact matcher")
}

// A config an older CLI wrote, with bare commands, dead tool matchers, the
// retired post-todo hook and no timeouts, gets every hook this CLI writes that
// is absent and nothing else: the old entries stay, so the config still reads
// as outdated, which doctor reports with the `entire agent add` fix.
func TestInstallMissingHooks_LeavesOutdatedHooksAlone(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	ctx := context.Background()
	writeSettingsFile(t, tempDir, `{
  "hooks": {
    "Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "entire hooks claude-code stop"}]}],
    "PreToolUse": [{"matcher": "Task", "hooks": [{"type": "command", "command": "entire hooks claude-code pre-task"}]}],
    "PostToolUse": [
      {"matcher": "Task", "hooks": [{"type": "command", "command": "entire hooks claude-code post-task"}]},
      {"matcher": "TodoWrite", "hooks": [{"type": "command", "command": "entire hooks claude-code post-todo"}]}
    ]
  }
}`)
	c := &ClaudeCodeAgent{}
	require.True(t, c.MissingRequiredHooks(ctx))

	added, err := c.InstallMissingHooks(ctx)
	require.NoError(t, err)
	require.False(t, c.MissingRequiredHooks(ctx))
	require.Equal(t, HooksOutdated, CheckHookConfig(ctx), "the old entries are left for `entire agent add`")

	settings := readClaudeSettings(t, tempDir)
	preTask, postTask := entireToolUseHookCommands(projectHookCommands)
	assertHookExists(t, settings.Hooks.PreToolUse, subagentToolMatcher, preTask, "pre-task under Agent")
	assertHookExists(t, settings.Hooks.PostToolUse, subagentToolMatcher, postTask, "post-task under Agent")
	assertHookExists(t, settings.Hooks.PostToolUse, skillToolMatcher, postTask, "post-task under Skill")
	assertHookExists(t, settings.Hooks.PostToolUse, sessionIntentToolMatcher, entireSessionIntentHookCommand(projectHookCommands), "session-intent under every tool")
	simple := entireSimpleHooks(projectHookCommands)
	for _, h := range simple {
		if !requiredSimpleHookTypes[h.hookType] {
			if h.hookType != "Stop" { // Stop is there in its bare form
				require.Empty(t, hooksOfType(t, settings, h.hookType), "%s is not required and was not there, so it stays out", h.hookType)
			}
			continue
		}
		assertHookExists(t, hooksOfType(t, settings, h.hookType), h.matcher, h.command, h.hookType)
	}
	// 4 tool-use entries plus the required simple hooks.
	require.Equal(t, 4+len(requiredSimpleHookTypes), added)

	bareStop, ok := lookupHook(settings.Hooks.Stop, "", "entire hooks claude-code stop")
	require.True(t, ok, "the bare Stop command was dropped or rewritten")
	require.Equal(t, 0, bareStop.Timeout, "no timeout backfilled on the old entry")
	require.Len(t, settings.Hooks.Stop[0].Hooks, 1, "no second Stop hook added beside the bare one")
	assertHookExists(t, settings.Hooks.PreToolUse, "Task", "entire hooks claude-code pre-task", "pre-task under the dead Task matcher")
	assertHookExists(t, settings.Hooks.PostToolUse, "TodoWrite", "entire hooks claude-code post-todo", "the retired post-todo hook")
}

// hooksOfType returns the parsed hook list for hookType.
func hooksOfType(t *testing.T, settings ClaudeSettings, hookType string) []ClaudeHookMatcher {
	t.Helper()
	switch hookType {
	case "SessionStart":
		return settings.Hooks.SessionStart
	case "SessionEnd":
		return settings.Hooks.SessionEnd
	case "Stop":
		return settings.Hooks.Stop
	case "StopFailure":
		return settings.Hooks.StopFailure
	case "SubagentStart":
		return settings.Hooks.SubagentStart
	case "SubagentStop":
		return settings.Hooks.SubagentStop
	case "UserPromptSubmit":
		return settings.Hooks.UserPromptSubmit
	}
	t.Fatalf("unknown hook type %q", hookType)
	return nil
}

// With nothing missing the file is not written, even when it holds things the
// full install would change: a retired deny rule and an Entire hook without
// its timeout. Those are other doctor repairs, each announced on its own.
func TestInstallMissingHooks_NothingMissingWritesNothing(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	ctx := context.Background()
	c := &ClaudeCodeAgent{}
	_, err := c.InstallHooks(ctx, false)
	require.NoError(t, err)
	path := filepath.Join(tempDir, ".claude", "settings.json")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var settings struct {
		Hooks       map[string]json.RawMessage `json:"hooks"`
		Permissions map[string]any             `json:"permissions,omitempty"`
	}
	require.NoError(t, json.Unmarshal(data, &settings))
	settings.Permissions = map[string]any{"deny": []any{agentpkg.MetadataDenyRule}}
	var stop []ClaudeHookMatcher
	require.NoError(t, json.Unmarshal(settings.Hooks["Stop"], &stop))
	stop[0].Hooks[0].Timeout = 0
	settings.Hooks["Stop"], err = json.Marshal(stop)
	require.NoError(t, err)
	before, err := json.MarshalIndent(settings, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, before, 0o600))
	require.True(t, c.HasStaleManagedHooks(ctx), "the full install would rewrite this file")

	added, err := c.InstallMissingHooks(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, added)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after), "nothing missing, so nothing written")
}

// An unreadable settings file is an error, not an empty config to fill:
// writing a fresh file over one that could not be read would drop everything
// in it.
func TestInstallMissingHooks_UnreadableSettingsErrors(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	writeSettingsFile(t, tempDir, `{not json`)

	_, err := (&ClaudeCodeAgent{}).InstallMissingHooks(context.Background())
	require.Error(t, err)
	data, err := os.ReadFile(filepath.Join(tempDir, ".claude", "settings.json"))
	require.NoError(t, err)
	require.Equal(t, `{not json`, string(data))
}

// A hook type Entire installs into that does not parse is refused, not
// rewritten: the lenient install would turn it into an empty matcher that
// runs for every tool, and this path promises to change nothing it did not add.
func TestInstallMissingHooks_RefusesUnparseableHookType(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	c := &ClaudeCodeAgent{}
	_, err := c.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	editClaudeHooks(t, tempDir, func(hooks map[string]any) {
		hooks["PostToolUse"] = withoutIntentMatcher(t, hooks["PostToolUse"])
		hooks["PreToolUse"] = []any{map[string]any{"matcher": 7, "hooks": []any{map[string]any{"command": "odd"}}}}
	})
	path := filepath.Join(tempDir, ".claude", "settings.json")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	_, err = c.InstallMissingHooks(context.Background())
	require.Error(t, err)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
}

// Only the hook types that gained an entry are written back, so a hook type
// Entire installs into but did not touch keeps its content, including an
// empty list the full install would delete.
func TestInstallMissingHooks_WritesOnlyChangedHookTypes(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	c := &ClaudeCodeAgent{}
	_, err := c.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	editClaudeHooks(t, tempDir, func(hooks map[string]any) {
		hooks["PostToolUse"] = withoutIntentMatcher(t, hooks["PostToolUse"])
		hooks["SessionEnd"] = []any{}
	})

	added, err := c.InstallMissingHooks(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, added)
	data, err := os.ReadFile(filepath.Join(tempDir, ".claude", "settings.json"))
	require.NoError(t, err)
	var settings struct {
		Hooks map[string]json.RawMessage `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(data, &settings))
	require.JSONEq(t, `[]`, string(settings.Hooks["SessionEnd"]), "an untouched hook type was rewritten")
}

// The add-only install adds the hooks missingRequiredHooks demands and no
// other, so the two CLIs sharing a config never disagree about a hook this
// one writes but the check does not require.
func TestInstallMissingHooks_AddsOnlyRequiredHooks(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	c := &ClaudeCodeAgent{}
	_, err := c.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	editClaudeHooks(t, tempDir, func(hooks map[string]any) {
		hooks["PostToolUse"] = withoutIntentMatcher(t, hooks["PostToolUse"])
		delete(hooks, "SessionStart")
	})

	added, err := c.InstallMissingHooks(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, added)
	settings := readClaudeSettings(t, tempDir)
	require.Empty(t, settings.Hooks.SessionStart, "SessionStart is not required, so the add-only install leaves it out")
}

// requiredSimpleHookTypes must name exactly the simple hook types whose
// absence missingRequiredHooks reports, so the add-only install and the check
// read "missing" the same way.
func TestRequiredSimpleHookTypes_MatchMissingRequiredHooks(t *testing.T) {
	for _, h := range entireSimpleHooks(projectHookCommands) {
		t.Run(h.hookType, func(t *testing.T) {
			tempDir := t.TempDir()
			t.Chdir(tempDir)
			_, err := (&ClaudeCodeAgent{}).InstallHooks(context.Background(), false)
			require.NoError(t, err)
			if h.hookType == "Stop" {
				t.Skip("Stop is the install marker: without it the config reads as not installed")
			}
			editClaudeHooks(t, tempDir, func(hooks map[string]any) { delete(hooks, h.hookType) })
			require.Equal(t, requiredSimpleHookTypes[h.hookType], missingRequiredHooks(readClaudeSettings(t, tempDir)))
		})
	}
}
